package session

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
	"w2x/internal/session/provision"
	"w2x/internal/session/query"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// queryDeps 在临时 HOME 下使用真实生产装配构造依赖。
//
// 空 HOME 下 `session list` 不需要真实 Whistle，因此这里同时覆盖“生产装配能跑通”这一事实，
// 又绝不读写真实的 `~/.w2x`。
func queryDeps(t *testing.T) Deps {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return DefaultDeps()
}

// runWithDeps 执行一次 CLI 调用。
func runWithDeps(t *testing.T, deps Deps, args ...string) (int, string, string) {
	t.Helper()
	return runCLI(t, deps, args...)
}

// TestListModuleContract 锁定 list 的 collection 策略与 item 上限。
func TestListModuleContract(t *testing.T) {
	module := ListModule(Deps{})
	if module.Descriptor.ID != "session.list" || module.Descriptor.DataVersion != dataVersion {
		t.Fatalf("descriptor = %+v", module.Descriptor)
	}
	if module.Collection == nil {
		t.Fatal("list must be a collectable stream")
	}
	if module.Collection.MaxItems != 256 || module.Collection.MaxBytes != 4*1024*1024 {
		t.Fatalf("collection = %+v", module.Collection)
	}
	if module.Collection.EmptyText != "No w2x sessions." {
		t.Fatalf("emptyText = %q", module.Collection.EmptyText)
	}
	if module.MaxItemBytes != 256*1024 {
		t.Fatalf("maxItemBytes = %d", module.MaxItemBytes)
	}
	statusModule := StatusModule(Deps{})
	if statusModule.Descriptor.ID != "session.status" || statusModule.Collection != nil {
		t.Fatalf("status descriptor = %+v", statusModule.Descriptor)
	}
	if statusModule.MaxItemBytes != 256*1024 {
		t.Fatalf("status maxItemBytes = %d", statusModule.MaxItemBytes)
	}
}

// TestQueryHelpRequiresNoDependencies 校验 help 不解析任何依赖，也不访问进程或状态。
func TestQueryHelpRequiresNoDependencies(t *testing.T) {
	deps := Deps{ResolveQuery: func(context.Context) (query.Deps, error) {
		t.Fatalf("help must not resolve query dependencies")
		return query.Deps{}, nil
	}}
	for _, command := range []string{"status", "list"} {
		code, stdout, stderr := runWithDeps(t, deps, "session", command, "--help")
		if code != 0 || stderr != "" || stdout == "" {
			t.Fatalf("%s help: code=%d stderr=%q", command, code, stderr)
		}
	}
}

// TestListEmptyHomeOutputs 校验空列表在三种格式下的完整成功结果。
func TestListEmptyHomeOutputs(t *testing.T) {
	deps := queryDeps(t)

	code, stdout, stderr := runWithDeps(t, deps, "session", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("empty json: code=%d stderr=%q", code, stderr)
	}
	envelope := decodeJSON(t, stdout)
	data, ok := envelope["data"].([]any)
	if !ok || len(data) != 0 {
		t.Fatalf("data = %v", envelope["data"])
	}
	meta := envelope["meta"].(map[string]any)
	if meta["count"] != float64(0) || meta["partial"] != false {
		t.Fatalf("meta = %v", meta)
	}
	hints := envelope["hints"].([]any)
	if len(hints) != 1 {
		t.Fatalf("hints = %v", hints)
	}
	hint := hints[0].(map[string]any)
	if hint["code"] != "SESSION_CREATE_FIRST" || hint["kind"] != "next-step" {
		t.Fatalf("hint = %v", hint)
	}
	if _, hasCommand := hint["command"]; hasCommand {
		t.Fatalf("empty-list hint must not carry argv: %v", hint)
	}

	code, stdout, stderr = runWithDeps(t, deps, "session", "list", "--format", "ndjson")
	if code != 0 || stderr != "" {
		t.Fatalf("empty ndjson: code=%d stderr=%q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("ndjson frames = %v", lines)
	}
	end := decodeJSON(t, lines[1])
	if end["type"] != "end" || end["ok"] != true || end["meta"].(map[string]any)["count"] != float64(0) {
		t.Fatalf("end = %v", end)
	}

	code, stdout, stderr = runWithDeps(t, deps, "session", "list", "--format", "text")
	if code != 0 || stderr != "" {
		t.Fatalf("empty text: code=%d stderr=%q", code, stderr)
	}
	if !strings.HasPrefix(stdout, "No w2x sessions.\n") {
		t.Fatalf("text = %q", stdout)
	}
	if !strings.Contains(stdout, "SESSION_CREATE_FIRST") {
		t.Fatalf("empty text must render the outer hint: %q", stdout)
	}
}

// TestStatusRejectsNDJSON 校验 status 是 unary，NDJSON 返回统一的格式错误。
func TestStatusRejectsNDJSON(t *testing.T) {
	code, stdout, stderr := runWithDeps(t, queryDeps(t), "session", "status", "--format", "ndjson")
	if code != protocol.ExitUsage || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	envelope := decodeJSON(t, stderr)
	errObject := envelope["error"].(map[string]any)
	if errObject["code"] != protocol.CodeFormatUnsupported || errObject["category"] != "usage" {
		t.Fatalf("error = %v", errObject)
	}
	// status 是 unary：NDJSON 不可用，换成 NDJSON 并不能修复，因此不提供格式建议。
	if hints := envelope["hints"].([]any); len(hints) != 0 {
		t.Fatalf("hints = %v", hints)
	}
}

// TestStatusTargetErrors 校验缺目标与不存在目标的稳定错误码。
func TestStatusTargetErrors(t *testing.T) {
	deps := queryDeps(t)
	code, stdout, stderr := runWithDeps(t, deps, "session", "status")
	if code != protocol.ExitFailure || stdout != "" {
		t.Fatalf("missing target: code=%d stdout=%q", code, stdout)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != session.CodeTargetRequired {
		t.Fatalf("stderr = %q", stderr)
	}

	code, _, stderr = runWithDeps(t, deps, "session", "status", "missing-session")
	if code != protocol.ExitFailure {
		t.Fatalf("not found: code=%d", code)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != session.CodeNotFound {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestStatusWaitIsNotRegistered 校验推迟的 --wait 不会被静默接受。
func TestStatusWaitIsNotRegistered(t *testing.T) {
	code, _, stderr := runWithDeps(t, queryDeps(t), "session", "status", "--wait")
	if code != protocol.ExitUsage {
		t.Fatalf("code = %d", code)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != protocol.CodeUnknownOption {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestListRejectsPositionalArguments 校验 list 不接受位置参数。
func TestListRejectsPositionalArguments(t *testing.T) {
	code, _, stderr := runWithDeps(t, queryDeps(t), "session", "list", "extra")
	if code != protocol.ExitUsage {
		t.Fatalf("code = %d", code)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != protocol.CodeArgumentInvalid {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestProductionQueryAssembly 用真实 Module 构造验证生产装配。
//
// 只检查依赖非 nil 并跑两条不需要真实 Whistle 的路径：之前两个工作包都出现过“单测全用假依赖，
// 生产装配漏依赖”的问题，因此这里刻意不注入 query.Deps。
func TestProductionQueryAssembly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	deps := DefaultDeps()
	if deps.ResolveQuery == nil {
		t.Fatal("ResolveQuery is not wired")
	}
	resolved, err := deps.ResolveQuery(context.Background())
	if err != nil {
		t.Fatalf("ResolveQuery: %v", err)
	}
	if resolved.Repository == nil {
		t.Fatal("query repository is nil")
	}
	if resolved.Paths.Root() == "" {
		t.Fatal("query paths are empty")
	}
	if resolved.Provision.Paths.Root() == "" || resolved.Provision.Process == nil {
		t.Fatalf("provision deps are incomplete: %+v", resolved.Provision.Limits)
	}
	if resolved.Provision.ControlClient == nil || resolved.Provision.Clock == nil {
		t.Fatal("provision control client or clock is nil")
	}
	if resolved.Prover == nil {
		t.Fatal("ownership prover is nil")
	}
	if resolved.EnvLookup == nil {
		t.Fatal("environment lookup is nil")
	}
	if resolved.Workspaces == nil {
		t.Fatal("attachment port is nil")
	}
	// 省略 positional 的 status 必须走真实 discovery；pending journal 会安全失败。
	if _, ok := resolved.Workspaces.(*workspace.Discovery); !ok {
		t.Fatalf("workspace port = %T, want the real *workspace.Discovery", resolved.Workspaces)
	}
	// 只读 attachment 快照复用同一 discovery（只观察 epoch/journal，不 reconcile）。
	if resolved.Attachments == nil {
		t.Fatal("attachment snapshot port is nil")
	}
	if _, ok := resolved.Attachments.(*workspace.Discovery); !ok {
		t.Fatalf("attachment snapshot port = %T, want the real *workspace.Discovery", resolved.Attachments)
	}
	// 回执必须接真实账本：漏接会让已永久删除的 UUID 被报成 SESSION_NOT_FOUND。
	if _, ok := resolved.Receipts.(*killstore.Store); !ok {
		t.Fatalf("receipt port = %T, want the real *killstore.Store", resolved.Receipts)
	}
	if resolved.Limits.StatusProbe <= 0 || resolved.Limits.ListItemProbe <= 0 || resolved.Limits.ListTotalProbe <= 0 {
		t.Fatalf("limits = %+v", resolved.Limits)
	}

	var stdout, stderr bytes.Buffer
	spec := cli.Spec{
		Modules: []cli.Module{ListModule(deps), StatusModule(deps)},
		Groups:  []cli.Group{Group()},
	}
	env := cli.Env{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	}
	if code := cli.Run(context.Background(), env, []string{"session", "list"}, spec); code != 0 {
		t.Fatalf("session list exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"data":[]`) {
		t.Fatalf("list output = %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := cli.Run(context.Background(), env, []string{"session", "status", "missing-session"}, spec); code != 1 {
		t.Fatalf("session status exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), session.CodeNotFound) {
		t.Fatalf("status stderr = %q", stderr.String())
	}
	// 生产装配下查询也不得创建状态根以外的目录。
	if _, err := os.Stat(filepath.Join(home, ".w2x", "go-v1", "locks")); !os.IsNotExist(err) {
		t.Fatalf("query must not create lock directories: %v", err)
	}
}

// TestQueryRaceFreePlaceholder 保证并发执行的 list 不会因共享状态产生竞态。
//
// 它同时覆盖“同一个 UseCase 被顺序复用”的常见用法（Agent 连续调用两次）。
func TestQuerySequentialReuse(t *testing.T) {
	deps := queryDeps(t)
	var wait sync.WaitGroup
	for i := 0; i < 2; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			code, _, stderr := runWithDeps(t, deps, "session", "list", "--format", "ndjson")
			if code != 0 {
				t.Errorf("list exit=%d stderr=%s", code, stderr)
			}
		}()
	}
	wait.Wait()
}

// seedStoppedSession 在临时 HOME 下写入一个 stopped Session（state + active name 记录）。
//
// stopped 不参与探测，因此这里只需要 schema 合法的 state，不必构造 plan 一致的运行身份；
// 它用于在 CLI 层覆盖非空 list/status 的 JSON、NDJSON 与 text 输出。
func seedStoppedSession(t *testing.T, home, name string) (string, *session.Repository) {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: stubLocks{}})
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	clock := session.SystemClock{}
	sessionID := "550e8400-e29b-41d4-a716-4466554400aa"
	operationID := "650e8400-e29b-41d4-a716-4466554400aa"
	storageValue := session.ManagedStorage{
		LogicalStorage:  "w2x-go1-550e8400-e29b-41d4-a716-4466554400aa-0123456789abcdef0123456789abcdef",
		StorageDir:      filepath.Join(home, "custom_dirs", "storage"),
		WhistleDataBase: filepath.Join(home, "whistle-data"),
		WhistleDataRoot: filepath.Join(home, "whistle-data", ".whistle"),
		CustomDirsRoot:  filepath.Join(home, "whistle-data", ".whistle", "custom_dirs"),
	}
	installation := session.Installation{
		Version: "2.10.9", StartingVersion: "8.0.3",
		PackageRoot:     filepath.Join(home, "whistle"),
		CliEntry:        filepath.Join(home, "whistle", "bin", "whistle.js"),
		MainEntry:       filepath.Join(home, "whistle", "index.js"),
		NodeExecutable:  filepath.Join(home, "bin", "node"),
		WhistleDataBase: storageValue.WhistleDataBase,
		WhistleDataRoot: storageValue.WhistleDataRoot,
		CustomDirsRoot:  storageValue.CustomDirsRoot,
	}
	now := session.FormatTimestamp(clock.Now())
	state := &session.StoppedState{
		Meta: session.Meta{
			SchemaVersion: session.StateSchemaVersion, Revision: 4, ID: sessionID, Name: name,
			Kind: session.KindManaged, CreationOperationID: operationID,
			LaunchIntent: session.LaunchIntent{
				RequestCache: session.RequestCacheSetting{Size: 3000, Source: session.SourceDefault},
				Plugins:      session.PluginPlan{Mode: session.PluginModeDefault, Requested: []session.RequestedPlugin{}},
			},
			Attachments: []session.Attachment{}, CreatedAt: now, UpdatedAt: now,
		},
		Status:  session.StatusStopped,
		Storage: storageValue,
		LastRun: session.LastRun{
			IncarnationID:  "750e8400-e29b-41d4-a716-4466554400aa",
			Storage:        storageValue.LogicalStorage,
			WhistleVersion: "2.10.9",
			BindHost:       session.BindHost,
			Port:           18099,
			LanURLs:        []string{},
			StartedAt:      now,
			StoppedAt:      now,
		},
		Resources: session.StoppedResources{
			AttemptID: operationID, CandidateID: "cand-seed", Installation: installation,
			ChildEnvironment: session.ChildEnvironment{
				Version: 1, NodeExecutable: installation.NodeExecutable,
				WhistleCliEntry:    installation.CliEntry,
				StartingDataDirEnv: filepath.Join(home, "starting"),
				StartingExecPath:   installation.NodeExecutable,
				WhistleDataBase:    storageValue.WhistleDataBase,
				ClearedKeys:        []string{},
				ClearedPrefixes:    []string{},
			},
			ExpectedMain: installation.MainEntry,
			MetadataFile: filepath.Join(home, "starting", "metadata.json"),
			ErrorFile:    filepath.Join(home, "starting", "error.log"),
		},
		FailureAudit: []session.FailureAuditEntry{},
	}
	document, err := session.EncodeState(state)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	directory := filepath.Join(paths.SessionsRoot(), sessionID)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir session: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(filepath.Join(directory, "session.json"), document); err != nil {
		t.Fatalf("write state: %v", err)
	}
	record := session.NewNameRecord(name, sessionID, operationID, clock).Activated(clock)
	recordDocument, err := session.EncodeNameRecord(record)
	if err != nil {
		t.Fatalf("EncodeNameRecord: %v", err)
	}
	if err := os.MkdirAll(paths.NamesRoot(), 0o700); err != nil {
		t.Fatalf("mkdir names: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(filepath.Join(paths.NamesRoot(), name+".json"), recordDocument); err != nil {
		t.Fatalf("write name record: %v", err)
	}
	return sessionID, repository
}

// TestQueryWithStoppedSessionCoversFormats 在 CLI 层覆盖非空 list/status 的三种格式。
func TestQueryWithStoppedSessionCoversFormats(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	name := "stopped-demo"
	sessionID, repository := seedStoppedSession(t, home, name)
	statePath, err := repository.StatePath(sessionID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	provisioned, err := provision.New(provision.Deps{
		Paths:       paths,
		Process:     stubProcess{},
		Identity:    process.New(process.Options{}),
		Clock:       session.SystemClock{},
		Environment: func() []string { return []string{"PATH=/usr/bin:/bin"} },
	})
	if err != nil {
		t.Fatalf("provision.New: %v", err)
	}
	deps := Deps{ResolveQuery: func(context.Context) (query.Deps, error) {
		return query.Deps{
			Repository: repository,
			Provision:  provisioned,
			Prover:     stubProcess{},
			Limits:     query.DefaultLimits(),
		}, nil
	}}

	// 1. list JSON：单个 item，durable=stopped，health not-probed，hints 带 session start。
	code, stdout, stderr := runWithDeps(t, deps, "session", "list")
	if code != 0 {
		t.Fatalf("list exit=%d stderr=%s", code, stderr)
	}
	envelope := decodeJSON(t, stdout)
	data := envelope["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("data = %v", data)
	}
	item := data[0].(map[string]any)
	sessionObject := item["session"].(map[string]any)
	if sessionObject["id"] != sessionID || sessionObject["lifecycle"] != "stopped" {
		t.Fatalf("session = %v", sessionObject)
	}
	health := item["health"].(map[string]any)
	if health["status"] != "not-probed" || health["probeScope"] != "none" {
		t.Fatalf("health = %v", health)
	}
	durable := item["durable"].(map[string]any)
	if durable["storage"] != "w2x-go1-550e8400-e29b-41d4-a716-4466554400aa-0123456789abcdef0123456789abcdef" {
		t.Fatalf("durable = %v", durable)
	}
	if lastRun := durable["lastRun"].(map[string]any); lastRun["port"] != float64(18099) {
		t.Fatalf("lastRun = %v", lastRun)
	}
	hints := item["hints"].([]any)
	if len(hints) != 1 || hints[0].(map[string]any)["code"] != "SESSION_START" {
		t.Fatalf("hints = %v", hints)
	}
	argv := hints[0].(map[string]any)["command"].(map[string]any)["argv"].([]any)
	if len(argv) != 4 || argv[0] != "w2x" || argv[3] != sessionID {
		t.Fatalf("argv = %v", argv)
	}

	// 2. list NDJSON：start/item/end，count=1。
	code, stdout, stderr = runWithDeps(t, deps, "session", "list", "--format", "ndjson")
	if code != 0 {
		t.Fatalf("list ndjson exit=%d stderr=%s", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 3 {
		t.Fatalf("ndjson frames = %v", lines)
	}
	end := decodeJSON(t, lines[2])
	if end["meta"].(map[string]any)["count"] != float64(1) {
		t.Fatalf("end = %v", end)
	}

	// 3. list text：item 文本块 + item 注解。
	code, stdout, stderr = runWithDeps(t, deps, "session", "list", "--format", "text")
	if code != 0 || stderr != "" {
		t.Fatalf("list text exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "Session: "+name) || !strings.Contains(stdout, "Lifecycle: stopped") {
		t.Fatalf("text = %q", stdout)
	}
	if !strings.Contains(stdout, "Hint [SESSION_START]") {
		t.Fatalf("text must render item hints: %q", stdout)
	}

	// 4. status JSON（按 name 与 UUID 都能定位）。
	for _, selector := range []string{name, sessionID} {
		code, stdout, stderr = runWithDeps(t, deps, "session", "status", selector)
		if code != 0 {
			t.Fatalf("status %s exit=%d stderr=%s", selector, code, stderr)
		}
		statusEnvelope := decodeJSON(t, stdout)
		statusItem := statusEnvelope["data"].(map[string]any)
		if statusItem["session"].(map[string]any)["id"] != sessionID {
			t.Fatalf("status %s data = %v", selector, statusItem)
		}
		if len(statusEnvelope["warnings"].([]any)) != 0 || len(statusEnvelope["hints"].([]any)) != 0 {
			t.Fatalf("status outer annotations must be empty: %v", statusEnvelope)
		}
	}

	// 5. status text。
	code, stdout, stderr = runWithDeps(t, deps, "session", "status", name, "--format", "text")
	if code != 0 || stderr != "" {
		t.Fatalf("status text exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "Lifecycle: stopped") || !strings.Contains(stdout, "Hint [SESSION_START]") {
		t.Fatalf("status text = %q", stdout)
	}

	// 6. 只读：state 字节不变，也没有创建锁目录。
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("re-read state: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("state file changed during read-only queries")
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x", "go-v1", "locks")); !os.IsNotExist(err) {
		t.Fatalf("queries must not create lock directories: %v", err)
	}
}

// seedLocks 是写回执账本用的内存锁端口。
//
// 回执账本只要求“写入发生在 kill-audit 锁内”，不校验真实目录；测试用内存锁避免在沙箱里触发
// 真实锁所需的进程身份采集。
type seedLocks struct{ count int }

// Acquire 返回一个内存 handle。
func (l *seedLocks) Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error) {
	l.count++
	return &lock.Handle{
		Resource: resource, Operation: operation, OperationID: operationID,
		OwnerToken: fmt.Sprintf("90000000-0000-4000-8000-%012d", l.count),
	}, nil
}

// AssertOwned 总是通过。
func (l *seedLocks) AssertOwned(*lock.Handle) error { return nil }

// Release 总是成功。
func (l *seedLocks) Release(*lock.Handle) lock.ReleaseResult {
	return lock.ReleaseResult{Released: true}
}

// seedIdentity 返回固定的 live birth token。
type seedIdentity struct{}

// Observe 返回 live 观察。
func (seedIdentity) Observe(int) process.Observation {
	return process.Live("linux-proc-v1:11111111-1111-1111-1111-111111111111:7", process.PrecisionTick)
}

// Compare 只实现端口要求；回执写入不使用它。
func (seedIdentity) Compare(string, process.Observation) process.Comparison {
	return process.Comparison{Status: process.ComparisonSame}
}

// seedCompletedReceipt 在临时 HOME 的账本文件里写一条 completed 回执。
//
// 它用真实 killstore 的 Reserve/Mutate 路径写出 canonical 字节，因此随后由生产装配读回时覆盖的是
// 真正的严格解码与过期判定，而不是测试自造的 JSON。
func seedCompletedReceipt(t *testing.T, home, sessionID, name string, finalized bool) {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	store, err := killstore.NewStore(killstore.Options{
		Paths: paths, Locks: &seedLocks{}, Clock: session.SystemClock{}, Identity: seedIdentity{},
	})
	if err != nil {
		t.Fatalf("killstore.NewStore: %v", err)
	}
	operationID := "650e8400-e29b-41d4-a716-4466554400bb"
	previous := string(session.StatusStopped)
	reservation, err := store.Reserve(context.Background(), killstore.ReserveInput{
		OperationID:       operationID,
		ReceiptID:         "750e8400-e29b-41d4-a716-4466554400bb",
		SessionID:         sessionID,
		SessionName:       name,
		Target:            killstore.Target{Kind: killstore.TargetUnallocated},
		PreviousLifecycle: &previous,
		ClaimToken:        "850e8400-e29b-41d4-a716-4466554400bb",
	})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if reservation.Kind != killstore.ReserveKindNew {
		t.Fatalf("reservation = %+v", reservation)
	}
	if _, err := store.Mutate(sessionID, operationID, func(receipt *killstore.Receipt) error {
		stamp := session.FormatTimestamp(session.SystemClock{}.Now())
		receipt.Phase = killstore.PhaseCompleted
		receipt.DeletedAt = &stamp
		receipt.NameMappingFinalized = finalized
		return nil
	}); err != nil {
		t.Fatalf("Mutate(completed): %v", err)
	}
}

// TestQueryProductionReceiptsUseKillstore 校验 query 生产装配接的是真实回执账本。
//
// 它同时断言装配类型与行为：completed/nameMappingFinalized 的 UUID 返回 SESSION_ALREADY_KILLED，
// 未收尾的 completed 回执返回 SESSION_KILL_IN_PROGRESS——而不是“不存在”。
func TestQueryProductionReceiptsUseKillstore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	deps := DefaultDeps()
	resolved, err := deps.ResolveQuery(context.Background())
	if err != nil {
		t.Fatalf("ResolveQuery: %v", err)
	}
	if _, ok := resolved.Receipts.(*killstore.Store); !ok {
		t.Fatalf("query receipts = %T, want the real *killstore.Store", resolved.Receipts)
	}

	cases := []struct {
		sessionID string
		name      string
		finalized bool
		code      string
	}{
		{"550e8400-e29b-41d4-a716-4466554400bb", "killed-finalized", true, session.CodeAlreadyKilled},
		{"550e8400-e29b-41d4-a716-4466554400bc", "killed-unfinalized", false, session.CodeKillInProgress},
	}
	for _, testCase := range cases {
		seedCompletedReceipt(t, home, testCase.sessionID, testCase.name, testCase.finalized)
		code, stdout, stderr := runWithDeps(t, deps, "session", "status", testCase.sessionID)
		if code != protocol.ExitFailure || stdout != "" {
			t.Fatalf("%s: exit=%d stdout=%q stderr=%q", testCase.code, code, stdout, stderr)
		}
		errObject := decodeJSON(t, stderr)["error"].(map[string]any)
		if errObject["code"] != testCase.code {
			t.Fatalf("%s: error = %v", testCase.code, errObject)
		}
	}
}
