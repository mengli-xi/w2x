//go:build integration

package session

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/cli"
	"w2x/internal/commands/record"
	"w2x/internal/diagnostics"
	"w2x/internal/session"
	"w2x/internal/session/create"
	"w2x/internal/storage"
	"w2x/internal/whistle/proc"
)

// 本文件的断言依据：
//   - 诊断格式、字段与生命周期：docs/diagnostics.md §2–§5 与 ADR 0020 R36（Go 自己的契约，
//     不是 Whistle 私有 API）；
//   - `session new/stop/kill` 的退出码与 data 形状：docs/session-new.md、
//     session-stop-start.md、session-kill.md；
//   - 真实 Whistle 2.10.9 的启动/停止能力：contracts/whistle-2.10.9-process.md。
//
// 它不依赖 httptest：不需要经代理发流量，只需要真实实例被建出、可查、可停、可删。

// runCLIWithDiagnostics 与 runCLIWith 相同，但像生产一样接上诊断钩子。
//
// 生产装配在 cmd/w2x/spec.go；这里用同一个 diagnostics.Default()，钩子按当前 HOME 解析目标 Session。
func runCLIWithDiagnostics(ctx context.Context, deps Deps, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(ctx, cli.Env{
		Stdin:     strings.NewReader(""),
		Stdout:    &stdout,
		Stderr:    &stderr,
		LookupEnv: os.LookupEnv,
	}, args, cli.Spec{
		// 模块集合与生产一致：session 组 + record 组（后者用来制造一条“能解析到目标但会失败”的命令）。
		Modules: append(Modules(deps), record.Modules(record.DefaultDeps())...),
		Groups:  []cli.Group{Group(), record.Group()},
		// 与 cmd/w2x/spec.go 用同一个生产钩子。
		Diagnostics: diagnostics.Default(),
	})
	return code, stdout.String(), stderr.String()
}

// readDiagnosticEvents 读取某 Session 的诊断事件行（不存在返回空）。
func readDiagnosticEvents(t *testing.T, paths storage.Paths, sessionID string) []map[string]any {
	t.Helper()
	directory, err := paths.SessionDiagnosticsDirectory(sessionID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(directory, diagnostics.EventsFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read events: %v", err)
	}
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("event line is not JSON: %q: %v", line, err)
		}
		events = append(events, event)
	}
	return events
}

// TestIntegrationSessionDiagnosticsLifecycle 在真实 Whistle 2.10.9 上验证诊断日志的完整生命周期：
// `session new` 不写 → 可解析命令各写一行 → `session stop` 后仍在 → `session kill` 后目录消失。
func TestIntegrationSessionDiagnosticsLifecycle(t *testing.T) {
	requireProcessTable(t)
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
	deps := assembly.deps
	paths := assembly.paths

	name := "it-diag-2e5a0f"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	code, stdoutText, stderrText := runCLIWithDiagnostics(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderrText, stdoutText)
	}
	envelope := decodeEnvelope(t, stdoutText)
	sessionID := envelope.Data.Session.Session.ID
	if sessionID == "" {
		t.Fatalf("session new returned no id: %s", stdoutText)
	}
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)

	// `session new` 在 state 发布前没有目标，不写诊断。
	if events := readDiagnosticEvents(t, paths, sessionID); len(events) != 0 {
		t.Fatalf("session new must not write diagnostics: %v", events)
	}

	state, err := assembly.repository.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState(%s): %v", sessionID, err)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("state = %T, want running", state)
	}

	// 可解析到 Session 的命令在结束时追加一行。
	code, stdoutText, stderrText = runCLIWithDiagnostics(ctx, deps, "session", "status", sessionID)
	if code != 0 {
		t.Fatalf("session status exit=%d stderr=%s stdout=%s", code, stderrText, stdoutText)
	}
	events := readDiagnosticEvents(t, paths, sessionID)
	if len(events) != 1 {
		t.Fatalf("events after status = %d, want 1: %v", len(events), events)
	}
	first := events[0]
	if first["schemaVersion"] != float64(diagnostics.SchemaVersion) {
		t.Fatalf("schemaVersion = %v, want %d", first["schemaVersion"], diagnostics.SchemaVersion)
	}
	if self, ok := first["self"].(map[string]any); !ok || len(self) != 2 {
		t.Fatalf("self = %v, want cpuMs/maxRssBytes object", first["self"])
	}
	if _, hasWaitReason := first["waitReason"]; hasWaitReason {
		t.Fatalf("session.status must not carry waitReason: %v", first)
	}
	if commandOf(t, first) != "session.status" {
		t.Fatalf("command = %v", first["command"])
	}
	if first["lifecycle"] != string(session.StatusRunning) {
		t.Fatalf("lifecycle = %v, want running", first["lifecycle"])
	}
	if first["sourceEpoch"] != running.CurrentRun.IncarnationID {
		t.Fatalf("sourceEpoch = %v, want %q", first["sourceEpoch"], running.CurrentRun.IncarnationID)
	}
	outcome, _ := first["outcome"].(map[string]any)
	if outcome["status"] != "success" {
		t.Fatalf("outcome = %v", outcome)
	}
	assertDiagnosticsPrivate(t, paths, sessionID)

	// 第二条命令走 `W2X_SESSION` 解析（而不是位置 selector），同时验证目标来源优先级。
	// 它的结果同样只按真实退出码断言：错误码的闭合集合由单测覆盖，集成用例不猜测 record 的失败形态。
	t.Setenv(session.EnvSession, sessionID)
	code, stdoutText, stderrText = runCLIWithDiagnostics(ctx, deps, "record", "status", "no-such-record")
	events = readDiagnosticEvents(t, paths, sessionID)
	if len(events) != 2 {
		t.Fatalf("events after second command = %d, want 2: %v (exit=%d stderr=%s stdout=%s)",
			len(events), events, code, stderrText, stdoutText)
	}
	second := events[1]
	if commandOf(t, second) != "record.status" {
		t.Fatalf("command = %v", second["command"])
	}
	secondOutcome, _ := second["outcome"].(map[string]any)
	if code == 0 {
		if secondOutcome["status"] != "success" {
			t.Fatalf("outcome = %v, want success for exit 0", secondOutcome)
		}
	} else if secondOutcome["status"] != "error" || secondOutcome["code"] == "" || secondOutcome["category"] == "" {
		t.Fatalf("outcome = %v, want category/code for exit %d", secondOutcome, code)
	}
	t.Setenv(session.EnvSession, "")

	// stop 保留日志，并追加一条 lifecycle=stopped 的行。
	code, stdoutText, stderrText = runCLIWithDiagnostics(ctx, deps, "session", "stop", sessionID)
	if code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderrText, stdoutText)
	}
	events = readDiagnosticEvents(t, paths, sessionID)
	if len(events) != 3 {
		t.Fatalf("events after stop = %d, want 3: %v", len(events), events)
	}
	stopEvent := events[2]
	if commandOf(t, stopEvent) != "session.stop" || stopEvent["lifecycle"] != string(session.StatusStopped) {
		t.Fatalf("stop event = %v", stopEvent)
	}
	if stopEvent["sourceEpoch"] != nil {
		t.Fatalf("stopped session must report null sourceEpoch, got %v", stopEvent["sourceEpoch"])
	}

	// kill 随 Session 目录一起删除诊断；kill 自己不写诊断。
	code, stdoutText, stderrText = runCLIWithDiagnostics(ctx, deps, "session", "kill", sessionID, "--force")
	if code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, stderrText, stdoutText)
	}
	directory, err := paths.SessionDiagnosticsDirectory(sessionID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("diagnostics directory must be gone after kill: %v", err)
	}
	sessionDirectory, err := paths.SessionDirectory(sessionID)
	if err != nil {
		t.Fatalf("SessionDirectory: %v", err)
	}
	if _, err := os.Stat(sessionDirectory); !os.IsNotExist(err) {
		t.Fatalf("session directory must be gone after kill: %v", err)
	}
}

// assertDiagnosticsPrivate 断言诊断目录 0700、文件 0600。
func assertDiagnosticsPrivate(t *testing.T, paths storage.Paths, sessionID string) {
	t.Helper()
	directory, err := paths.SessionDiagnosticsDirectory(sessionID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	dirInfo, err := os.Stat(directory)
	if err != nil {
		t.Fatalf("stat diagnostics: %v", err)
	}
	if dirInfo.Mode().Perm() != storage.PrivateDirectoryMode {
		t.Fatalf("diagnostics directory mode = %v, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(filepath.Join(directory, diagnostics.EventsFileName))
	if err != nil {
		t.Fatalf("stat events: %v", err)
	}
	if fileInfo.Mode().Perm() != storage.PrivateFileMode {
		t.Fatalf("events file mode = %v, want 0600", fileInfo.Mode().Perm())
	}
}

// commandOf 读取事件里的命令 ID。
func commandOf(t *testing.T, event map[string]any) string {
	t.Helper()
	command, ok := event["command"].(map[string]any)
	if !ok {
		t.Fatalf("event has no command: %v", event)
	}
	id, _ := command["id"].(string)
	return id
}
