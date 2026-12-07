package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/query"
	"w2x/internal/storage"
	"w2x/internal/whistle/proc"
)

// TestStatsModuleContract 锁定 `session.stats` 的描述符、item 上限与帮助文本。
func TestStatsModuleContract(t *testing.T) {
	module := StatsModule(Deps{})
	if module.Descriptor.ID != "session.stats" || module.Descriptor.DataVersion != 1 {
		t.Fatalf("descriptor = %+v", module.Descriptor)
	}
	if module.Collection != nil {
		t.Fatalf("stats must be unary, got collection %+v", module.Collection)
	}
	if module.MaxItemBytes != maxItemBytes {
		t.Fatalf("maxItemBytes = %d", module.MaxItemBytes)
	}
}

// TestStatsHelpNeedsNoDependencies 覆盖 `--help` 不解析任何依赖。
func TestStatsHelpNeedsNoDependencies(t *testing.T) {
	deps := Deps{ResolveQuery: func(context.Context) (query.Deps, error) {
		t.Fatalf("help must not resolve query dependencies")
		return query.Deps{}, nil
	}}
	code, stdout, stderr := runWithDeps(t, deps, "session", "stats", "--help")
	if code != 0 || stderr != "" || stdout == "" {
		t.Fatalf("help: code=%d stderr=%q", code, stderr)
	}
	// 帮助必须写明 CPU 窗口长度：命令约等 1 s 是用户可观察的成本。
	for _, expected := range []string{"1 s", "alive/gone/corrupt", "SESSION_NOT_RUNNING", "2 s", "150 ms", "SESSION_STATS_UNAVAILABLE"} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("help is missing %q:\n%s", expected, stdout)
		}
	}
}

// TestStatsRejectsNDJSON 覆盖 unary 命令拒绝 NDJSON，且不执行 handler。
func TestStatsRejectsNDJSON(t *testing.T) {
	deps := Deps{ResolveQuery: func(context.Context) (query.Deps, error) {
		t.Fatalf("an unsupported format must not resolve dependencies")
		return query.Deps{}, nil
	}}
	code, _, stderr := runWithDeps(t, deps, "session", "stats", "--format", "ndjson")
	if code != protocol.ExitUsage {
		t.Fatalf("code = %d", code)
	}
	if got := decodeJSON(t, stderr)["error"].(map[string]any)["code"]; got != protocol.CodeFormatUnsupported {
		t.Fatalf("code = %v", got)
	}
}

// TestStatsProductionDepsAreWired 覆盖生产装配：真实构造函数、关键依赖非 nil 且确实被调用。
//
// 它不伪造依赖：Identity 用 `process.New`、Processes 用 `proc.PSSampler` 的生产装配值，并各自发起
// 一次真实调用。darwin 身份使用进程内 sysctl，采样仍依赖 `/bin/ps`；环境不可读时各自 fail closed，
// 用例仍检查生产装配没有把依赖留成 nil。
func TestStatsProductionDepsAreWired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	deps := DefaultDeps()
	if deps.ResolveQuery == nil {
		t.Fatalf("ResolveQuery must be wired")
	}
	resolved, err := deps.ResolveQuery(context.Background())
	if err != nil {
		t.Fatalf("ResolveQuery: %v", err)
	}
	if resolved.Identity == nil || resolved.Processes == nil {
		t.Fatalf("stats dependencies are incomplete: %+v", resolved)
	}
	if resolved.Limits.StatsCPUWindow != query.DefaultStatsCPUWindow {
		t.Fatalf("stats cpu window = %v", resolved.Limits.StatsCPUWindow)
	}
	if resolved.Limits.StatsCPUWindow != time.Second {
		t.Fatalf("help promises a 1 s window, limits say %v", resolved.Limits.StatsCPUWindow)
	}
	if _, ok := resolved.Processes.(*proc.PSSampler); !ok {
		t.Fatalf("process sampler must be the production ps sampler, got %T", resolved.Processes)
	}
	// 关键依赖的第一次真实调用：身份观察与进程表采样。
	observation := resolved.Identity.Observe(os.Getpid())
	if observation.Status != process.StatusLive {
		t.Logf("process birth identity unavailable in this sandbox: %s", observation.Reason)
	}
	if _, sampleErr := resolved.Processes.Sample(context.Background()); sampleErr != nil {
		t.Logf("process table sampling unavailable in this sandbox: %v", sampleErr)
	}
	useCase, err := query.New(resolved)
	if err != nil {
		t.Fatalf("query.New: %v", err)
	}
	// 目标不存在时命令层仍然可用：错误来自真实 repository，而不是空装配。
	missing := "550e8400-e29b-41d4-a716-446655440000"
	if _, statsErr := useCase.Stats(context.Background(), query.StatsInput{Session: &missing}); statsErr == nil {
		t.Fatalf("Stats on a missing session must fail")
	} else if code := protocol.FromError(statsErr).Code; code != session.CodeNotFound {
		t.Fatalf("code = %s", code)
	}
}

// TestStatsReportsNotFound 覆盖 CLI 层对不存在目标的稳定错误与退出码。
func TestStatsReportsNotFound(t *testing.T) {
	deps := queryDeps(t)
	code, stdout, stderr := runWithDeps(t, deps, "session", "stats", "550e8400-e29b-41d4-a716-446655440000")
	if code != protocol.ExitFailure || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	if got := decodeJSON(t, stderr)["error"].(map[string]any)["code"]; got != session.CodeNotFound {
		t.Fatalf("code = %v", got)
	}
}

type missingPIDSampler struct{}

func (missingPIDSampler) Sample(context.Context) ([]proc.ProcessRow, error) {
	return []proc.ProcessRow{{PID: 1, PPID: 0, RSSBytes: 1024, CPUTimeMs: 1}}, nil
}

// TestStatsCLISurfacesMissingWhistlePIDWarning 覆盖命令层 JSON envelope 与 text 输出携带主进程缺失 warning。
func TestStatsCLISurfacesMissingWhistlePIDWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	running := seedRunningSessionForStats(t, home)
	base := DefaultDeps()
	deps := Deps{
		ResolveQuery: func(ctx context.Context) (query.Deps, error) {
			resolved, err := base.ResolveQuery(ctx)
			if err != nil {
				return query.Deps{}, err
			}
			resolved.Processes = missingPIDSampler{}
			resolved.Sleep = func(context.Context, time.Duration) error { return nil }
			return resolved, nil
		},
	}

	code, stdout, stderr := runWithDeps(t, deps, "session", "stats", running.ID)
	if code != protocol.ExitOK || stderr != "" {
		t.Fatalf("json stats: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	envelope := decodeJSON(t, stdout)
	data := envelope["data"].(map[string]any)
	whistle := data["whistle"].(map[string]any)
	if whistle["processCount"] != float64(0) || whistle["rssBytes"] != nil {
		t.Fatalf("whistle = %v", whistle)
	}
	warnings, _ := envelope["warnings"].([]any)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want 1", envelope["warnings"])
	}
	first := warnings[0].(map[string]any)
	if first["code"] != query.CodeWhistlePIDNotFound {
		t.Fatalf("warning = %v", first)
	}

	code, stdout, stderr = runWithDeps(t, deps, "session", "stats", running.ID, "--format", "text")
	if code != protocol.ExitOK || stderr != "" {
		t.Fatalf("text stats: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "Warning ["+query.CodeWhistlePIDNotFound+"]:") {
		t.Fatalf("text output missing warning:\n%s", stdout)
	}
}

// seedRunningSessionForStats 在临时 HOME 写入已交付 running 夹具与匹配 name 索引。
func seedRunningSessionForStats(t *testing.T, home string) *session.RunningState {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("NewPaths: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "session", "testdata", "session-running-from-checkpoint-1.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	state, err := session.DecodeState(raw)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	running := state.(*session.RunningState)
	encoded, err := session.EncodeState(running)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.SessionsRoot()); err != nil {
		t.Fatalf("ensure sessions root: %v", err)
	}
	dir, err := paths.SessionDirectory(running.ID)
	if err != nil {
		t.Fatalf("SessionDirectory: %v", err)
	}
	if err := storage.CreatePrivateDirectoryExclusive(dir); err != nil {
		t.Fatalf("create session dir: %v", err)
	}
	if err := storage.CreatePrivateFileExclusive(filepath.Join(dir, "session.json"), encoded); err != nil {
		t.Fatalf("write session.json: %v", err)
	}
	record := session.NewNameRecord(running.Name, running.ID, running.CreationOperationID, session.SystemClock{}).Activated(session.SystemClock{})
	nameDoc, err := session.EncodeNameRecord(record)
	if err != nil {
		t.Fatalf("EncodeNameRecord: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.NamesRoot()); err != nil {
		t.Fatalf("ensure names root: %v", err)
	}
	if err := storage.CreatePrivateFileExclusive(filepath.Join(paths.NamesRoot(), running.Name+".json"), nameDoc); err != nil {
		t.Fatalf("write name record: %v", err)
	}
	return running
}
