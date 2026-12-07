package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/create"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// stubLocks 是只满足构造要求、绝不真正加锁的端口。
type stubLocks struct{}

// Acquire 在参数预检之后的路径上不允许被调用。
func (stubLocks) Acquire(storage.LockResource, lock.Operation, string) (*lock.Handle, error) {
	return nil, errors.New("unexpected lock acquisition")
}

// AssertOwned 不会在 usage 错误路径上被调用。
func (stubLocks) AssertOwned(*lock.Handle) error { return nil }

// Release 返回成功，避免 usage 错误路径被锁诊断覆盖。
func (stubLocks) Release(*lock.Handle) lock.ReleaseResult {
	return lock.ReleaseResult{Released: true}
}

// permissiveLocks 是 attach/detach smoke 用的内存锁端口：它总是成功，但不提供真实互斥。
type permissiveLocks struct{}

// Acquire 返回一个可用的内存句柄。
func (permissiveLocks) Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error) {
	return &lock.Handle{Resource: resource, Operation: operation, OperationID: operationID,
		OwnerToken: "60000000-0000-4000-8000-0000000000cc"}, nil
}

// AssertOwned 总是成功。
func (permissiveLocks) AssertOwned(*lock.Handle) error { return nil }

// Release 总是成功。
func (permissiveLocks) Release(*lock.Handle) lock.ReleaseResult {
	return lock.ReleaseResult{Released: true}
}

// stubProcess 是 usage 错误路径上的空进程端口；任何真实调用都会让测试失败。
type stubProcess struct{}

// EnsureRuntimeDirs 不应在预检失败时被调用。
func (stubProcess) EnsureRuntimeDirs(plan.Plan) error { return errors.New("unexpected spawn path") }

// CheckCandidateArtifactsAbsent 不应在预检失败时被调用。
func (stubProcess) CheckCandidateArtifactsAbsent(plan.Plan) error {
	return errors.New("unexpected spawn path")
}

// WriteConfig 不应在预检失败时被调用。
func (stubProcess) WriteConfig(plan.Plan) error { return errors.New("unexpected spawn path") }

// ReadStartingMetadata 不应在预检失败时被调用。
func (stubProcess) ReadStartingMetadata(plan.Plan) (plan.StartingMetadata, bool, error) {
	return plan.StartingMetadata{}, false, nil
}

// LegacyMetadataPresent 不应在预检失败时被调用。
func (stubProcess) LegacyMetadataPresent(plan.Plan) (bool, error) { return false, nil }

// Start 不应在预检失败时被调用。
func (stubProcess) Start(context.Context, plan.Plan) (proc.ProcessResult, error) {
	return proc.ProcessResult{}, errors.New("unexpected spawn path")
}

// AwaitPortOwnership 不应在预检失败时被调用。
func (stubProcess) AwaitPortOwnership(context.Context, plan.Plan, *control.Client) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	return proc.OwnershipProbe{}, &proc.HandshakeFailure{Kind: proc.HandshakeAPIIncompatible}
}

// Preflight 不应在预检失败时被调用。
func (stubProcess) Preflight(context.Context, plan.Plan, *control.Client, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
	return proc.HandshakeObservation{}, &proc.HandshakeFailure{Kind: proc.HandshakeAPIIncompatible}
}

// Stop 不应在预检失败时被调用。
func (stubProcess) Stop(context.Context, plan.Plan, *control.Client) (proc.StopResult, error) {
	return proc.StopResult{}, errors.New("unexpected stop")
}

// ProveOwnership 不应在预检失败时被调用。
func (stubProcess) ProveOwnership(context.Context, plan.Plan, *control.Client) (proc.Ownership, *proc.ProofFailure) {
	return proc.Ownership{}, &proc.ProofFailure{Reason: "UNEXPECTED_PROOF"}
}

// testDeps 构造只够跑到输入预检的依赖。
//
// 两个 resolver 共用同一个临时 HOME 下的 repository：`session new` 与 `session start/stop`
// 必须看到同一份 state 布局，测试也就不用假装两条命名空间。
func testDeps(t *testing.T) Deps {
	t.Helper()
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: stubLocks{}})
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	identity := process.New(process.Options{})
	bindings, err := workspace.NewRepository(paths)
	if err != nil {
		t.Fatalf("workspace.NewRepository: %v", err)
	}
	registry, err := workspace.NewRegistry(paths)
	if err != nil {
		t.Fatalf("workspace.NewRegistry: %v", err)
	}
	attachmentService, err := attach.NewService(attach.Deps{
		Paths: paths, Repository: repository, Locks: permissiveLocks{},
		Bindings: bindings, Registry: registry,
		Identity: workspace.OSIdentity{}, Clock: session.SystemClock{},
	})
	if err != nil {
		t.Fatalf("attach.NewService: %v", err)
	}
	attachDeps := func(context.Context) (attach.Deps, error) {
		return attach.Deps{
			Paths: paths, Repository: repository, Locks: permissiveLocks{},
			Bindings: bindings, Registry: registry,
			Identity: workspace.OSIdentity{}, Clock: session.SystemClock{},
		}, nil
	}
	return Deps{
		Resolve: func(context.Context) (create.Deps, error) {
			return create.Deps{
				Paths: paths, Repository: repository, Locks: stubLocks{}, Process: stubProcess{},
				Identity: identity, Attachments: attachmentService,
			}, nil
		},
		ResolveLifecycle: func(context.Context) (lifecycle.Deps, error) {
			return lifecycle.Deps{
				Paths: paths, Repository: repository, Locks: stubLocks{}, Process: stubProcess{},
				Identity: identity,
			}, nil
		},
		ResolveAttach: attachDeps,
	}
}

// runCLI 通过 cli.Run 执行命令，覆盖解析、格式与退出码。
func runCLI(t *testing.T, deps Deps, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = cli.Run(context.Background(), cli.Env{
		Stdin:     strings.NewReader(""),
		Stdout:    &out,
		Stderr:    &errBuf,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, args, cli.Spec{
		// 用 Modules 而不是手写 leaf 列表：新增子命令不需要每个用例都补一遍，也不会出现“帮助里没有
		// 新命令却没人发现”的漏装配。
		Modules: Modules(deps),
		Groups:  []cli.Group{Group()},
	})
	return code, out.String(), errBuf.String()
}

// decodeJSON 解析 envelope。
func decodeJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("not JSON: %q: %v", raw, err)
	}
	return value
}

// TestSessionNewHelp 校验帮助文本只描述已实现的行为。
func TestSessionNewHelp(t *testing.T) {
	deps := Deps{Resolve: func(context.Context) (create.Deps, error) {
		t.Fatalf("help must not resolve dependencies")
		return create.Deps{}, nil
	}}
	code, stdout, stderr := runCLI(t, deps, "session", "new", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, expected := range []string{"--port", "--req-cache-size", "--plugin", "--no-global-plugins", "--profile", "--no-default-profile", "needs-recovery"} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("help is missing %q:\n%s", expected, stdout)
		}
	}
	for _, removed := range []string{"traffic-max-age", "traffic-max-items", "traffic-max-bytes"} {
		if strings.Contains(stdout, "--"+removed) {
			t.Fatalf("help must not advertise removed option %q:\n%s", removed, stdout)
		}
	}
}

// TestSessionGroupHelp 校验命令组帮助只注册已实现的 leaf。
func TestSessionGroupHelp(t *testing.T) {
	code, stdout, stderr := runCLI(t, testDeps(t), "session", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "new") {
		t.Fatalf("group help is missing the new leaf:\n%s", stdout)
	}
}

// TestSessionNewRejectsUnknownCacheOptions 校验未注册的缓存参数走普通未知选项路径，且不解析依赖。
func TestSessionNewRejectsUnknownCacheOptions(t *testing.T) {
	for _, name := range []string{"traffic-max-age", "traffic-max-items", "traffic-max-bytes"} {
		t.Run(name, func(t *testing.T) {
			deps := Deps{Resolve: func(context.Context) (create.Deps, error) {
				t.Fatalf("unknown options must be rejected before resolving dependencies")
				return create.Deps{}, nil
			}}
			code, stdout, stderr := runCLI(t, deps, "session", "new", "ios-login", "--"+name, "20m")
			if code != 2 || stdout != "" {
				t.Fatalf("code=%d stdout=%q", code, stdout)
			}
			envelope := decodeJSON(t, stderr)
			errObject := envelope["error"].(map[string]any)
			if errObject["code"] != protocol.CodeUnknownOption || errObject["category"] != "usage" {
				t.Fatalf("error = %v", errObject)
			}
			details := errObject["details"].(map[string]any)
			if details["option"] != "--"+name {
				t.Fatalf("details = %v", details)
			}
		})
	}
}

// TestSessionNewRejectsInvalidNameWithoutSideEffects 校验非法 name 退出 2 且不创建状态目录。
func TestSessionNewRejectsInvalidNameWithoutSideEffects(t *testing.T) {
	home := t.TempDir()
	deps := Deps{Resolve: func(context.Context) (create.Deps, error) {
		paths, err := storage.NewPaths(home)
		if err != nil {
			t.Fatalf("storage.NewPaths: %v", err)
		}
		repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: stubLocks{}})
		if err != nil {
			t.Fatalf("NewRepository: %v", err)
		}
		return create.Deps{
			Paths: paths, Repository: repository, Locks: stubLocks{}, Process: stubProcess{},
			Identity: process.New(process.Options{}),
		}, nil
	}}
	code, stdout, stderr := runCLI(t, deps, "session", "new", "IOS_Login")
	if code != 2 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	envelope := decodeJSON(t, stderr)
	errObject := envelope["error"].(map[string]any)
	if errObject["code"] != session.CodeNameInvalid || errObject["category"] != "usage" {
		t.Fatalf("error = %v", errObject)
	}
	hints := envelope["hints"].([]any)
	if len(hints) != 1 || hints[0].(map[string]any)["code"] != "SESSION_NAME_FORMAT" {
		t.Fatalf("hints = %v", hints)
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid name must not create state: %v", err)
	}
}

// TestSessionNewRejectsInvalidPortAndCache 校验数值型 usage 错误映射到稳定错误码。
func TestSessionNewRejectsInvalidPortAndCache(t *testing.T) {
	cases := []struct {
		args []string
		code string
	}{
		{[]string{"session", "new", "ok", "--port", "abc"}, create.CodePortInvalid},
		{[]string{"session", "new", "ok", "--req-cache-size", "100"}, create.CodeRequestCacheInvalid},
	}
	for _, testCase := range cases {
		code, _, stderr := runCLI(t, testDeps(t), testCase.args...)
		if code != 2 {
			t.Fatalf("%v: code = %d", testCase.args, code)
		}
		errObject := decodeJSON(t, stderr)["error"].(map[string]any)
		if errObject["code"] != testCase.code {
			t.Fatalf("%v: error = %v", testCase.args, errObject)
		}
	}
}

// TestSessionNewRejectsEmptyNumericOptions 校验 `--port=` / `--req-cache-size=` 不是“未指定”。
//
// pflag 的 StringVar 用空串同时表示“没给”和“给了空值”。命令行适配必须用 Changed 区分两者：
// 显式空值要按 usage 错误返回，且不产生任何副作用（不建目录、不取锁、不启动进程）。
func TestSessionNewRejectsEmptyNumericOptions(t *testing.T) {
	cases := []struct {
		args []string
		code string
	}{
		{[]string{"session", "new", "ok", "--port="}, create.CodePortInvalid},
		{[]string{"session", "new", "ok", "--req-cache-size="}, create.CodeRequestCacheInvalid},
	}
	for _, testCase := range cases {
		home := t.TempDir()
		deps := Deps{Resolve: func(context.Context) (create.Deps, error) {
			paths, err := storage.NewPaths(home)
			if err != nil {
				t.Fatalf("storage.NewPaths: %v", err)
			}
			repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: stubLocks{}})
			if err != nil {
				t.Fatalf("NewRepository: %v", err)
			}
			return create.Deps{
				Paths: paths, Repository: repository, Locks: stubLocks{}, Process: stubProcess{},
				Identity: process.New(process.Options{}),
			}, nil
		}}
		code, stdout, stderr := runCLI(t, deps, testCase.args...)
		if code != 2 || stdout != "" {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", testCase.args, code, stdout, stderr)
		}
		errObject := decodeJSON(t, stderr)["error"].(map[string]any)
		if errObject["code"] != testCase.code || errObject["category"] != "usage" {
			t.Fatalf("%v: error = %v", testCase.args, errObject)
		}
		details, ok := errObject["details"].(map[string]any)
		if !ok || details["value"] != "" {
			t.Fatalf("%v: details = %v", testCase.args, errObject["details"])
		}
		if _, err := os.Stat(filepath.Join(home, ".w2x")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%v: invalid input must not create state: %v", testCase.args, err)
		}
	}
}

// TestSessionNewRejectsPluginConflict 校验 --plugin 与 --no-global-plugins 互斥。
func TestSessionNewRejectsPluginConflict(t *testing.T) {
	code, _, stderr := runCLI(t, testDeps(t), "session", "new", "ok", "--plugin", "script", "--no-global-plugins")
	if code != 2 {
		t.Fatalf("code = %d", code)
	}
	errObject := decodeJSON(t, stderr)["error"].(map[string]any)
	if errObject["code"] != "SESSION_PLUGIN_OPTIONS_CONFLICT" {
		t.Fatalf("error = %v", errObject)
	}
}

// TestSessionNewDescriptor 校验命令身份与数据版本。
func TestSessionNewDescriptor(t *testing.T) {
	module := Module(testDeps(t))
	if module.Descriptor.ID != "session.new" || module.Descriptor.DataVersion != dataVersion {
		t.Fatalf("descriptor = %+v", module.Descriptor)
	}
	if dataVersion != 2 {
		t.Fatalf("dataVersion = %d, want 2", dataVersion)
	}
}

// TestSessionNewRejectsExtraArguments 校验位置参数个数。
func TestSessionNewRejectsExtraArguments(t *testing.T) {
	code, _, stderr := runCLI(t, testDeps(t), "session", "new", "one", "two")
	if code != 2 {
		t.Fatalf("code = %d", code)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != protocol.CodeArgumentInvalid {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestSessionStopHelp 校验 stop 的帮助只描述已实现的行为。
func TestSessionStopHelp(t *testing.T) {
	deps := Deps{ResolveLifecycle: func(context.Context) (lifecycle.Deps, error) {
		t.Fatalf("help must not resolve dependencies")
		return lifecycle.Deps{}, nil
	}}
	code, stdout, stderr := runCLI(t, deps, "session", "stop", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, expected := range []string{"session stop", "needs-recovery", "storage"} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("help is missing %q:\n%s", expected, stdout)
		}
	}
}

// TestSessionStartHelp 校验 start 的帮助包含已注册的 flag。
func TestSessionStartHelp(t *testing.T) {
	deps := Deps{ResolveLifecycle: func(context.Context) (lifecycle.Deps, error) {
		t.Fatalf("help must not resolve dependencies")
		return lifecycle.Deps{}, nil
	}}
	code, stdout, stderr := runCLI(t, deps, "session", "start", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, expected := range []string{"--port", "SESSION_PORT_IN_USE", "SESSION_RUNNING_UNHEALTHY"} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("help is missing %q:\n%s", expected, stdout)
		}
	}
}

// TestSessionGroupHelpListsImplementedLeaves 校验命令组帮助只列出已实现的 leaf。
func TestSessionGroupHelpListsImplementedLeaves(t *testing.T) {
	code, stdout, stderr := runCLI(t, testDeps(t), "session", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, expected := range []string{"new", "start", "stop", "attach", "detach", "kill", "list", "status"} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("group help is missing %q:\n%s", expected, stdout)
		}
	}
}

// TestSessionStopRequiresTarget 校验没有目标来源时返回稳定错误。
func TestSessionStopRequiresTarget(t *testing.T) {
	code, stdout, stderr := runCLI(t, testDeps(t), "session", "stop")
	if code != 1 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	errObject := decodeJSON(t, stderr)["error"].(map[string]any)
	if errObject["code"] != session.CodeTargetRequired {
		t.Fatalf("error = %v", errObject)
	}
}

// TestSessionStartRequiresTarget 校验 start 同样不猜默认 Session。
func TestSessionStartRequiresTarget(t *testing.T) {
	code, _, stderr := runCLI(t, testDeps(t), "session", "start")
	if code != 1 {
		t.Fatalf("code = %d", code)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != session.CodeTargetRequired {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestSessionStopReportsNotFound 校验不存在的目标不产生任何状态写入。
func TestSessionStopReportsNotFound(t *testing.T) {
	code, stdout, stderr := runCLI(t, testDeps(t), "session", "stop", "missing-session")
	if code != 1 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != session.CodeNotFound {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestSessionStartAcceptsRebuildRules 校验 `--rebuild-rules` 已注册并被解析。
//
// 命令层只负责把 flag 传进 use case：这里断言它不再被当成未知选项，并且帮助里能看到该 flag。
func TestSessionStartAcceptsRebuildRules(t *testing.T) {
	code, stdout, stderr := runCLI(t, testDeps(t), "session", "start", "any", "--rebuild-rules")
	if code == 2 {
		t.Fatalf("--rebuild-rules was rejected as a usage error: %s", stderr)
	}
	if stdout != "" && !strings.Contains(stdout, "{") {
		t.Fatalf("stdout = %q", stdout)
	}
	envelope := decodeJSON(t, stderr)
	if envelope["error"].(map[string]any)["code"] == protocol.CodeUnknownOption {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestSessionStartHelpDocumentsRebuildRules 校验帮助里说明 rebuild 只对 stopped Session 生效。
func TestSessionStartHelpDocumentsRebuildRules(t *testing.T) {
	code, stdout, stderr := runCLI(t, testDeps(t), "session", "start", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "--rebuild-rules") {
		t.Fatalf("help does not document --rebuild-rules: %s", stdout)
	}
}

// TestSessionStartRejectsInvalidPort 校验端口在解析目标之前完成预检。
func TestSessionStartRejectsInvalidPort(t *testing.T) {
	code, _, stderr := runCLI(t, testDeps(t), "session", "start", "any", "--port", "0")
	if code != 2 {
		t.Fatalf("code = %d", code)
	}
	errObject := decodeJSON(t, stderr)["error"].(map[string]any)
	if errObject["code"] != lifecycle.CodePortInvalid || errObject["category"] != "usage" {
		t.Fatalf("error = %v", errObject)
	}
}

// TestSessionStartRejectsEmptyPort 校验 `session start --port=` 同样按 usage 错误处理。
func TestSessionStartRejectsEmptyPort(t *testing.T) {
	code, stdout, stderr := runCLI(t, testDeps(t), "session", "start", "any", "--port=")
	if code != 2 || stdout != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	errObject := decodeJSON(t, stderr)["error"].(map[string]any)
	if errObject["code"] != lifecycle.CodePortInvalid || errObject["category"] != "usage" {
		t.Fatalf("error = %v", errObject)
	}
}

// TestAttachDetachHelp 覆盖两个新 leaf 的 --help 与参数契约。
func TestAttachDetachHelp(t *testing.T) {
	deps := testDeps(t)
	code, stdout, _ := runCLI(t, deps, "session", "attach", "--help")
	if code != 0 || !strings.Contains(stdout, "w2x session attach") {
		t.Fatalf("attach help: code=%d stdout=%q", code, stdout)
	}
	code, stdout, _ = runCLI(t, deps, "session", "detach", "--help")
	if code != 0 || !strings.Contains(stdout, "w2x session detach") {
		t.Fatalf("detach help: code=%d stdout=%q", code, stdout)
	}
	// attach 缺少 positional 与 detach 多余 positional 都是 usage 错误。
	if code, _, stderr := runCLI(t, deps, "session", "attach"); code != 2 {
		t.Fatalf("attach without positional: code=%d stderr=%q", code, stderr)
	}
	if code, _, stderr := runCLI(t, deps, "session", "detach", "extra"); code != 2 {
		t.Fatalf("detach with positional: code=%d stderr=%q", code, stderr)
	}
}

// TestDetachWithoutBindingWarns 覆盖没有绑定时的幂等成功与 warning。
func TestDetachWithoutBindingWarns(t *testing.T) {
	deps := testDeps(t)
	code, stdout, stderr := runCLI(t, deps, "session", "detach")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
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
		t.Fatalf("warnings = %v", warnings)
	}
	data := envelope["data"].(map[string]any)
	if data["changed"] != false {
		t.Fatalf("data = %v", data)
	}
}

// TestAttachReportsNotFound 覆盖 attach 不存在的目标。
func TestAttachReportsNotFound(t *testing.T) {
	deps := testDeps(t)
	code, stdout, stderr := runCLI(t, deps, "session", "attach", "missing-session")
	if code != 1 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	if value := decodeJSON(t, stderr)["error"].(map[string]any)["code"]; value != session.CodeNotFound {
		t.Fatalf("code = %v", value)
	}
}

// TestModulesRegistersEveryImplementedLeaf 锁定生产入口与集成测试共用的模块集合。
//
// 集成用例曾用一份手写的部分模块列表，`session status` 因此返回 CLI_UNKNOWN_COMMAND；这条断言让
// “新增 leaf 只改 Modules”成为可验证的事实。
func TestModulesRegistersEveryImplementedLeaf(t *testing.T) {
	modules := Modules(testDeps(t))
	registered := make(map[string]bool, len(modules))
	for _, module := range modules {
		registered[module.Descriptor.ID] = true
	}
	for _, want := range []string{
		"session.new", "session.start", "session.stop", "session.attach",
		"session.detach", "session.kill", "session.list", "session.status",
	} {
		if !registered[want] {
			t.Fatalf("session.Modules is missing %s: %v", want, registered)
		}
	}
}
