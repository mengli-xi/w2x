package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/skillinstall"
	"w2x/internal/whistle/install"
)

type installRunner func(context.Context, install.Command) (install.Result, error)

func (f installRunner) Run(ctx context.Context, c install.Command) (install.Result, error) {
	return f(ctx, c)
}

// TestInstallThroughCLI 验证真实命令绑定、agent 默认/重复 flag、错误退出码与 stdout envelope 隔离。
func TestInstallThroughCLI(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "wsi-c-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, name := range []string{"node", "npx"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("fake"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		flags  []string
		exit   int
		code   string
		agents []string
	}{
		{name: "default", agents: []string{"claude-code", "codex"}},
		{name: "repeat", flags: []string{"--agent", "pi", "--agent", "codex", "--agent", "pi"}, agents: []string{"pi", "codex"}},
		{name: "text", flags: []string{"--format", "text"}, agents: []string{"claude-code", "codex"}},
		{name: "empty", flags: []string{"--agent="}, exit: 2, code: skillinstall.CodeAgentInvalid},
		{name: "invalid", flags: []string{"--agent", "not-an-agent"}, exit: 2, code: skillinstall.CodeAgentInvalid},
		{name: "positional", flags: []string{"unexpected"}, exit: 2},
		{name: "ndjson", flags: []string{"--format", "ndjson"}, exit: 2},
		{name: "failed", exit: 1, code: skillinstall.CodeInstallFailed},
		{name: "cancelled", exit: 1, code: "CLI_COMMAND_CANCELLED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d := skillinstall.DefaultDeps()
			d.TempRoot = root
			d.Runtime.LookupEnv = func(k string) (string, bool) { return root, k == "PATH" }
			d.Runtime.Runner = installRunner(func(_ context.Context, c install.Command) (install.Result, error) {
				if filepath.Base(c.Path) == "node" {
					return install.Result{Stdout: []byte("v24.18.0")}, nil
				}
				called = true
				if tc.name == "cancelled" {
					cancel()
					return install.Result{}, context.Canceled
				}
				if tc.name == "failed" {
					return install.Result{ExitCode: 5, Stderr: []byte("installer diagnostic")}, nil
				}
				return install.Result{Stdout: []byte("UPSTREAM NOISE\n[{\"name\":\"use-w2x\",\"status\":\"installed\",\"scope\":\"global\"}]"), Stderr: []byte("UPSTREAM STDERR")}, nil
			})
			var stdout, stderr bytes.Buffer
			argv := append([]string{"skills", "install"}, tc.flags...)
			exit := cli.Run(ctx, cli.Env{Stdout: &stdout, Stderr: &stderr, LookupEnv: func(string) (string, bool) { return "", false }}, argv, cli.Spec{Groups: []cli.Group{Group()}, Modules: []cli.Module{InstallModule(d)}})
			if exit != tc.exit {
				t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &stdout, &stderr)
			}
			if tc.exit == 2 && called {
				t.Fatal("installer called for usage error")
			}
			if tc.name == "text" {
				if stdout.String() != "Installed use-w2x for claude-code, codex (skills CLI 1.7.4).\n" {
					t.Fatalf("text=%q", &stdout)
				}
				return
			}
			if tc.code == "" && tc.exit != 0 {
				return
			}
			var env struct {
				OK      bool                 `json:"ok"`
				Command protocol.Descriptor  `json:"command"`
				Data    skillinstall.Outcome `json:"data"`
				Error   *protocol.Error      `json:"error"`
			}
			raw := stdout.Bytes()
			if tc.exit != 0 {
				if stdout.Len() != 0 {
					t.Fatalf("failure wrote stdout: %s", &stdout)
				}
				raw = stderr.Bytes()
			}
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("not a single envelope: %s (%v)", raw, err)
			}
			if tc.exit == 0 {
				if !env.OK || env.Command.ID != "skills.install" || env.Command.DataVersion != 1 || !reflect.DeepEqual(env.Data.Agents, tc.agents) {
					t.Fatalf("envelope=%+v", env)
				}
				if strings.Contains(stdout.String(), "UPSTREAM") || stderr.Len() != 0 {
					t.Fatalf("leaked child output: %s %s", &stdout, &stderr)
				}
			} else if env.Error == nil || env.Error.Code != tc.code {
				t.Fatalf("error=%+v", env.Error)
			}
		})
	}
}
