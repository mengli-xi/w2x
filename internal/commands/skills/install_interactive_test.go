package skills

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
	"w2x/internal/skillinstall"
	"w2x/internal/whistle/install"
)

// TestDevNullRequiresAgentThroughCLI 验证真实判定在任何预检前拒绝 /dev/null，不调用安装器。
func TestDevNullRequiresAgentThroughCLI(t *testing.T) {
	dev, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	d := skillinstall.DefaultDeps()
	d.WorkDir = func() (string, error) { t.Fatal("cwd read before rejecting /dev/null"); return "", nil }
	var stdout bytes.Buffer
	exit := cli.Run(context.Background(), cli.Env{Stdin: dev, Stdout: &stdout, Stderr: dev, LookupEnv: func(string) (string, bool) { return "", false }}, []string{"skills", "install"}, cli.Spec{Groups: []cli.Group{Group()}, Modules: []cli.Module{InstallModule(d)}})
	if exit != 2 || stdout.Len() != 0 {
		t.Fatalf("exit=%d stdout=%s", exit, &stdout)
	}
}

// TestInteractiveInstallThroughCLI 验证终端判定和 IO 从真实命令入口传到 Runner，不污染 stdout。
func TestInteractiveInstallThroughCLI(t *testing.T) {
	for _, kind := range []string{"success", "cancel", "verify-failed", "scan-spinner-cancel", "install-spinner-cancel"} {
		t.Run(kind, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			stdin := strings.NewReader("")
			d := skillinstall.DefaultDeps()
			d.TempRoot = t.TempDir()
			d.WorkDir = func() (string, error) { return d.TempRoot, nil }
			d.IsTerminal = func(stream any) bool { return stream == stdin || stream == &stderr }
			for _, name := range []string{"node", "npx"} {
				if err := os.WriteFile(filepath.Join(d.TempRoot, name), []byte("fixture"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			d.Runtime.LookupEnv = func(key string) (string, bool) { return d.TempRoot, key == "PATH" }
			var source string
			d.Runtime.Runner = installRunner(func(_ context.Context, c install.Command) (install.Result, error) {
				if filepath.Base(c.Path) == "node" {
					return install.Result{Stdout: []byte("v24.18.0")}, nil
				}
				if c.Args[2] == "add" {
					source = c.Args[3]
					if c.Stdin != stdin || c.Stdout != &stderr || c.Stderr != &stderr {
						t.Fatal("stdio not connected")
					}
					c.Stdout.Write([]byte("PROMPT\n"))
					if kind == "cancel" {
						return install.Result{Stdout: []byte("Installation cancelled")}, nil
					}
					if strings.HasSuffix(kind, "spinner-cancel") {
						return install.Result{Stdout: []byte("\x1b[?25h\x1b[32m◇\x1b[39m  Canceled\r\n\x1b[?25h")}, nil
					}
					return install.Result{}, nil
				}
				if kind == "verify-failed" {
					return install.Result{}, errors.New("private")
				}
				if len(c.Args) == 5 {
					return install.Result{Stdout: []byte("[]")}, nil
				}
				raw, _ := json.Marshal([]map[string]any{{"name": "use-w2x", "scope": "project", "agents": []string{"Codex"}, "source": source, "sourceType": "local"}})
				return install.Result{Stdout: raw}, nil
			})
			exit := cli.Run(context.Background(), cli.Env{Stdin: stdin, Stdout: &stdout, Stderr: &stderr, LookupEnv: func(string) (string, bool) { return "", false }}, []string{"skills", "install"}, cli.Spec{Groups: []cli.Group{Group()}, Modules: []cli.Module{InstallModule(d)}})
			if kind == "success" {
				var envelope struct {
					OK   bool                 `json:"ok"`
					Data skillinstall.Outcome `json:"data"`
				}
				if exit != 0 || json.Unmarshal(stdout.Bytes(), &envelope) != nil || !envelope.OK || envelope.Data.Scope != "project" || len(envelope.Data.Agents) != 0 || strings.Join(envelope.Data.AgentDisplayNames, ",") != "Codex" || stderr.String() != "PROMPT\n" {
					t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &stdout, &stderr)
				}
			} else {
				code := skillinstall.CodeInstallFailed
				if kind == "cancel" || strings.HasSuffix(kind, "spinner-cancel") {
					code = "CLI_COMMAND_CANCELLED"
				}
				if strings.HasSuffix(kind, "spinner-cancel") && !strings.Contains(stderr.String(), "some agents may already be installed") {
					t.Fatalf("partial effects not reported: %s", &stderr)
				}
				if exit != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), code) {
					t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &stdout, &stderr)
				}
			}
		})
	}
}
