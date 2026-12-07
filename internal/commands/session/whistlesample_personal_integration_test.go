//go:build integration && personal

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
	"w2x/internal/diagnostics"
	"w2x/internal/personal/whistlesample"
	"w2x/internal/session"
	"w2x/internal/session/create"
	"w2x/internal/whistle/proc"
)

// TestIntegrationPersonalWhistleSampling 在真实 Whistle 2.10.9 上验证 personal 资源采样落盘、10 分钟节流与 kill 保留。
func TestIntegrationPersonalWhistleSampling(t *testing.T) {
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
	diagHook := diagnostics.DefaultWithAfterAppend(whistlesample.DefaultHook())

	runWithPersonalDiag := func(ctx context.Context, args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(ctx, cli.Env{
			Stdin:     strings.NewReader(""),
			Stdout:    &stdout,
			Stderr:    &stderr,
			LookupEnv: os.LookupEnv,
		}, args, cli.Spec{
			Modules:     Modules(deps),
			Groups:      []cli.Group{Group()},
			Diagnostics: diagHook,
		})
		return code, stdout.String(), stderr.String()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	code, stdoutText, stderrText := runWithPersonalDiag(ctx, "session", "new", "it-wsamp-1a2b", "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderrText, stdoutText)
	}
	sessionID := decodeEnvelope(t, stdoutText).Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)

	state, err := assembly.repository.ReadState(sessionID)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	running := state.(*session.RunningState)

	// 第一次状态查询触发采样。
	if code, out, errText := runWithPersonalDiag(ctx, "session", "status", sessionID); code != 0 {
		t.Fatalf("session status exit=%d stderr=%s stdout=%s", code, errText, out)
	}
	samplePath := filepath.Join(paths.PersonalWhistleDir(), whistlesample.SamplesFileName)
	raw, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatalf("read whistle samples: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("samples = %d, want 1 (%s)", len(lines), raw)
	}
	var sample map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &sample); err != nil {
		t.Fatalf("decode sample: %v", err)
	}
	if sample["sourceEpoch"] != running.CurrentRun.IncarnationID {
		t.Fatalf("sourceEpoch = %v, want %q", sample["sourceEpoch"], running.CurrentRun.IncarnationID)
	}
	rss, _ := sample["rssBytes"].(float64)
	treeRSS, _ := sample["treeRssBytes"].(float64)
	procCount, _ := sample["processCount"].(float64)
	if rss <= 0 || treeRSS < rss || procCount < 1 {
		t.Fatalf("unexpected sample metrics: %v", sample)
	}

	// 立刻再跑一次状态查询：10 分钟节流生效，仍为 1 行。
	if code, out, errText := runWithPersonalDiag(ctx, "session", "status", sessionID); code != 0 {
		t.Fatalf("second session status exit=%d stderr=%s stdout=%s", code, errText, out)
	}
	raw2, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatalf("read whistle samples after second status: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(raw2)), "\n")); got != 1 {
		t.Fatalf("samples after throttle = %d, want 1", got)
	}

	// kill 不删 personal 采样文件。
	if code, out, errText := runWithPersonalDiag(ctx, "session", "kill", sessionID, "--force"); code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, errText, out)
	}
	if _, err := os.Stat(samplePath); err != nil {
		t.Fatalf("whistle samples must survive session kill: %v", err)
	}
}
