package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

const (
	// testSessionID 是合法的小写 UUID v4。
	testSessionID = "3f0f2c3a-1b2c-4d5e-8f90-112233445566"
	// testPort 是本包用例使用的监听端口（不需要真实监听）。
	testPort = 18899
)

// stubProcess 是永不触发的 WhistleProcess。
//
// 计划层用例只关心“生成计划时是否在副作用之前失败”，因此任何进程操作都必须被视为测试错误。
type stubProcess struct{}

func (stubProcess) EnsureRuntimeDirs(plan.Plan) error {
	return errors.New("unexpected EnsureRuntimeDirs")
}

func (stubProcess) CheckCandidateArtifactsAbsent(plan.Plan) error {
	return errors.New("unexpected CheckCandidateArtifactsAbsent")
}

func (stubProcess) WriteConfig(plan.Plan) error { return errors.New("unexpected WriteConfig") }

func (stubProcess) ReadStartingMetadata(plan.Plan) (plan.StartingMetadata, bool, error) {
	return plan.StartingMetadata{}, false, errors.New("unexpected ReadStartingMetadata")
}

func (stubProcess) LegacyMetadataPresent(plan.Plan) (bool, error) {
	return false, errors.New("unexpected LegacyMetadataPresent")
}

func (stubProcess) Start(context.Context, plan.Plan) (proc.ProcessResult, error) {
	return proc.ProcessResult{}, errors.New("unexpected Start")
}

func (stubProcess) AwaitPortOwnership(context.Context, plan.Plan, *control.Client) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	return proc.OwnershipProbe{}, &proc.HandshakeFailure{Kind: proc.HandshakePortOccupied, Reason: "unexpected"}
}

func (stubProcess) Preflight(context.Context, plan.Plan, *control.Client, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
	return proc.HandshakeObservation{}, &proc.HandshakeFailure{Kind: proc.HandshakePortOccupied, Reason: "unexpected"}
}

func (stubProcess) Stop(context.Context, plan.Plan, *control.Client) (proc.StopResult, error) {
	return proc.StopResult{}, errors.New("unexpected Stop")
}

// testIntent 返回默认 plugin 策略与 3000 request cache 的冻结意图。
func testIntent() session.LaunchIntent {
	return session.LaunchIntent{
		RequestCache: session.RequestCacheSetting{Size: 3000, Source: session.SourceDefault},
		Plugins:      session.PluginPlan{Mode: session.PluginModeDefault},
	}
}

// installationUnder 返回包根位于 root 下的冻结安装。
//
// root 只决定包根与数据根；私有安装把 root 放在 <HOME>/.w2x/go-v1/runtime 下，所以长 HOME 会
// 直接拉长 expectedMain 与两个派生文件名。
func installationUnder(root string) install.Installation {
	packageRoot := filepath.Join(root, "node_modules", "whistle")
	return install.Installation{
		Version:         "2.10.9",
		StartingVersion: "8.0.3",
		PackageRoot:     packageRoot,
		CliEntry:        filepath.Join(packageRoot, "bin", "whistle.js"),
		MainEntry:       filepath.Join(packageRoot, "index.js"),
		NodeExecutable:  filepath.Join(root, "bin", "node"),
		NodeVersion:     "24.0.0",
		WhistleDataBase: filepath.Join(root, "whistle-data"),
		WhistleDataRoot: filepath.Join(root, "whistle-data", ".whistle"),
		CustomDirsRoot:  filepath.Join(root, "whistle-data", ".whistle", "custom_dirs"),
		Source:          install.SourceManaged,
	}
}

// shortTempDir 返回 /tmp 下的短路径临时目录。
//
// starting 的派生文件名长度随包根增长，而评审环境的 TMPDIR 可能很长；合法路径的用例用短根，
// 避免用例自身触发长度检查。
func shortTempDir(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "w2x-prov-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

// newTestDeps 构造只依赖注入时钟之外默认实现的 Deps。
func newTestDeps(t *testing.T, home string) Deps {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	deps, err := New(Deps{
		Paths:    paths,
		Process:  stubProcess{},
		Identity: process.New(process.Options{}),
	})
	if err != nil {
		t.Fatalf("provision.New: %v", err)
	}
	return deps
}

// pathTooLongDetails 断言错误是 WHISTLE_RUNTIME_PATH_TOO_LONG，并返回 artifacts 条目。
func pathTooLongDetails(t *testing.T, err error) []protocol.Object {
	t.Helper()
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v, want *protocol.Error", err)
	}
	if pe.Code != CodeRuntimePathTooLong || pe.Category != protocol.CategoryOperational {
		t.Fatalf("code=%q category=%q", pe.Code, pe.Category)
	}
	if pe.Category.ExitCode() != 1 {
		t.Fatalf("exit code = %d", pe.Category.ExitCode())
	}
	if len(pe.Hints) == 0 || pe.Hints[0].Kind != protocol.HintRecovery {
		t.Fatalf("hints = %+v", pe.Hints)
	}
	raw, ok := pe.Details["artifacts"].([]any)
	if !ok || len(raw) == 0 {
		t.Fatalf("details = %+v", pe.Details)
	}
	artifacts := make([]protocol.Object, 0, len(raw))
	for _, item := range raw {
		entry, ok := item.(protocol.Object)
		if !ok {
			t.Fatalf("artifact entry = %#v", item)
		}
		artifacts = append(artifacts, entry)
	}
	return artifacts
}

// TestBuildPlanReportsRuntimePathTooLong 断言长 HOME 在生成 plan 时就报新错误码且不落地任何文件。
func TestBuildPlanReportsRuntimePathTooLong(t *testing.T) {
	home := "/" + strings.Repeat("h", 250)
	deps := newTestDeps(t, home)

	_, err := deps.BuildPlan(testSessionID, testIntent(), installationUnder(home), 0, testPort)
	if err == nil {
		t.Fatal("long HOME must fail before any side effect")
	}
	artifacts := pathTooLongDetails(t, err)
	byName := map[string]protocol.Object{}
	for _, artifact := range artifacts {
		name, _ := artifact["name"].(string)
		byName[name] = artifact
	}
	legacy, ok := byName["legacy-metadata"]
	if !ok {
		t.Fatalf("artifacts = %+v", artifacts)
	}
	bytes, _ := legacy["bytes"].(int)
	limit, _ := legacy["limitBytes"].(int)
	if bytes <= limit || limit != plan.MaxArtifactFileNameBytes {
		t.Fatalf("legacy-metadata bytes=%v limit=%v", legacy["bytes"], legacy["limitBytes"])
	}
	if _, reported := byName["starting-error"]; !reported {
		t.Fatalf("artifacts = %+v", artifacts)
	}
	// 零副作用：HOME 下的 w2x 根目录与 derived 路径都不能被创建。
	if _, statErr := os.Lstat(deps.Paths.Root()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("runtime root touched: %v", statErr)
	}
}

// TestPlanForRestartReportsRuntimePathTooLong 断言 `session start` 的重启计划同样报新错误码。
func TestPlanForRestartReportsRuntimePathTooLong(t *testing.T) {
	shortRoot := shortTempDir(t)
	deps := newTestDeps(t, shortRoot)
	intent := testIntent()
	valid, err := deps.BuildPlan(testSessionID, intent, installationUnder(shortRoot), 0, testPort)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	storageValue := session.ManagedStorageFromPlan(CandidatePlanFrom(valid, 0))

	// 数据根必须与冻结值一致，只有包根变长（对应换了更深的 Whistle 安装）。
	long := installationUnder("/" + strings.Repeat("h", 250))
	long.WhistleDataBase = storageValue.WhistleDataBase
	long.WhistleDataRoot = storageValue.WhistleDataRoot
	long.CustomDirsRoot = storageValue.CustomDirsRoot

	_, err = deps.PlanForRestart(testSessionID, intent, storageValue, long, testPort)
	if err == nil {
		t.Fatal("long package root must fail during restart planning")
	}
	artifacts := pathTooLongDetails(t, err)
	if len(artifacts) == 0 {
		t.Fatal("artifacts must not be empty")
	}
	if _, statErr := os.Lstat(deps.Paths.RuntimeRoot()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("restart planning touched the runtime root: %v", statErr)
	}
}
