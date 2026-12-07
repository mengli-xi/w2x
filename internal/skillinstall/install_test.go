package skillinstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/whistle/install"
	bundled "w2x/skills"
)

type runnerFunc func(context.Context, install.Command) (install.Result, error)

func (f runnerFunc) Run(ctx context.Context, c install.Command) (install.Result, error) {
	return f(ctx, c)
}

const successOutput = "summary from upstream\n[{\"name\":\"use-w2x\",\"status\":\"installed\",\"scope\":\"global\"}]\n"

// fixture 只创建假的可执行文件；所有命令都由 runner 截获，单测不会联网。
func fixture(t *testing.T, run runnerFunc) Deps {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "wsi-u-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, name := range []string{"node", "npx"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	runtime := install.Deps{LookupEnv: func(key string) (string, bool) { return root, key == "PATH" }, Files: install.OSFiles{}, Runner: runnerFunc(func(ctx context.Context, c install.Command) (install.Result, error) {
		if filepath.Base(c.Path) == "node" {
			return install.Result{Stdout: []byte("v22.20.0")}, nil
		}
		return run(ctx, c)
	})}
	return Deps{Documents: bundled.Load, Runtime: runtime, Env: []string{"HOME=/isolated", "DISABLE_TELEMETRY=0", "DO_NOT_TRACK=0", "KEEP=value"}, TempRoot: root, Limits: DefaultLimits(), WorkDir: func() (string, error) { return root, nil }, IsTerminal: func(any) bool { return false }}
}

func assertCode(t *testing.T, err error, code string) *protocol.Error {
	t.Helper()
	var p *protocol.Error
	if !errors.As(err, &p) || p.Code != code {
		t.Fatalf("err=%v, want %s", err, code)
	}
	return p
}

func TestInstallArgvEnvironmentSourceAndCleanup(t *testing.T) {
	var source string
	d := fixture(t, func(ctx context.Context, c install.Command) (install.Result, error) {
		source = c.Args[3]
		want := []string{"--yes", "skills@1.7.4", "add", source, "--global", "--agent", "claude-code", "codex", "--skill", "use-w2x", "--yes", "--json"}
		if !reflect.DeepEqual(c.Args, want) || !c.CaptureTail {
			t.Fatalf("command=%+v", c)
		}
		if !reflect.DeepEqual(c.Env, []string{"HOME=/isolated", "KEEP=value", "DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1"}) {
			t.Fatalf("env=%q", c.Env)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > DefaultLimits().Timeout {
			t.Fatal("missing bounded deadline")
		}
		for _, p := range []string{source, filepath.Join(source, "use-w2x")} {
			info, err := os.Stat(p)
			if err != nil || info.Mode().Perm() != 0700 {
				t.Fatalf("directory %s: %v %v", p, info, err)
			}
		}
		raw, err := os.ReadFile(filepath.Join(source, "use-w2x", "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		docs, _ := bundled.Load()
		wantDoc, _ := bundled.EntryPoint(docs)
		if string(raw) != string(wantDoc) {
			t.Fatal("not the current flavor entry point")
		}
		entries, _ := os.ReadDir(filepath.Join(source, "use-w2x"))
		if len(entries) != 1 {
			t.Fatal("exported more than SKILL.md")
		}
		return install.Result{Stdout: []byte(successOutput), Stderr: []byte("not w2x stdout")}, nil
	})
	out, err := Install(context.Background(), d, Options{Agents: []string{"claude-code", "codex"}})
	if err != nil || out.Skill != "use-w2x" || out.SkillsCLIVersion != "1.7.4" || !reflect.DeepEqual(out.Agents, []string{"claude-code", "codex"}) {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source not removed: %v", err)
	}
}

func TestInstallFailuresCleanSource(t *testing.T) {
	for _, tc := range []struct {
		name  string
		res   install.Result
		err   error
		stage string
	}{
		{"exit", install.Result{ExitCode: 7, Stdout: []byte("context\nlast stdout"), Stderr: []byte("last stderr")}, nil, "npx"},
		{"start", install.Result{}, errors.New("raw secret must not escape"), "npx"},
		{"invalid-result", install.Result{Stdout: []byte("not json")}, nil, "result"},
		{"partial-result", install.Result{Stdout: []byte(`[{"name":"use-w2x","status":"failed"}]`)}, nil, "result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var source string
			d := fixture(t, func(_ context.Context, c install.Command) (install.Result, error) {
				source = c.Args[3]
				return tc.res, tc.err
			})
			_, err := Install(context.Background(), d, Options{Agents: []string{"codex"}})
			p := assertCode(t, err, CodeInstallFailed)
			if p.Details["stage"] != tc.stage {
				t.Fatalf("details=%v", p.Details)
			}
			if tc.name == "exit" && p.Details["outputTail"] != "context\nlast stdout\nlast stderr" {
				t.Fatalf("tail=%v", p.Details)
			}
			if strings.Contains(p.Error(), "raw secret") {
				t.Fatal("raw error leaked")
			}
			if source == "" {
				t.Fatal("runner was not reached")
			}
			if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("source remains")
			}
		})
	}
}

func TestInstallCancellationAndTimeoutCleanAfterRunner(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "timeout"}[timeout], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var source string
			d := fixture(t, func(ctx context.Context, c install.Command) (install.Result, error) {
				source = c.Args[3]
				if !timeout {
					cancel()
				}
				<-ctx.Done()
				if _, err := os.Stat(filepath.Join(source, "use-w2x", "SKILL.md")); err != nil {
					t.Fatal("source removed before runner returned")
				}
				return install.Result{Stderr: []byte("interrupted")}, ctx.Err()
			})
			if timeout {
				d.Limits.Timeout = 100 * time.Millisecond
			}
			_, err := Install(ctx, d, Options{Agents: []string{"codex"}})
			if timeout {
				assertCode(t, err, CodeInstallTimeout)
			} else if !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v", err)
			}
			if source == "" {
				t.Fatal("runner was not reached")
			}
			if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("source remains")
			}
		})
	}
}

func TestInstallerPreflight(t *testing.T) {
	for _, kind := range []string{"no-npx", "no-node", "old-node", "bad-version", "node-start-failed", "node-exit"} {
		t.Run(kind, func(t *testing.T) {
			d := fixture(t, func(context.Context, install.Command) (install.Result, error) {
				t.Fatal("npx called")
				return install.Result{}, nil
			})
			path, _ := d.Runtime.LookupEnv("PATH")
			switch kind {
			case "no-npx":
				os.Remove(filepath.Join(path, "npx"))
			case "no-node":
				os.Remove(filepath.Join(path, "node"))
			default:
				d.Runtime.Runner = runnerFunc(func(_ context.Context, c install.Command) (install.Result, error) {
					if filepath.Base(c.Path) != "node" {
						t.Fatal("called npx")
					}
					switch kind {
					case "old-node":
						return install.Result{Stdout: []byte("v22.19.9")}, nil
					case "bad-version":
						return install.Result{Stdout: []byte("no version")}, nil
					case "node-exit":
						return install.Result{ExitCode: 1}, nil
					default:
						return install.Result{}, errors.New("secret")
					}
				})
			}
			_, err := Install(context.Background(), d, Options{Agents: []string{"codex"}})
			p := assertCode(t, err, CodeInstallerUnavailable)
			if p.Category != protocol.CategoryOperational {
				t.Fatal(p)
			}
		})
	}
}

func TestAgentsValidationBeforeEffects(t *testing.T) {
	for _, id := range []string{"", "no-such-agent", "Claude-Code", "*", "codex,claude-code", "codex codex", "--help", "codex\n"} {
		_, err := Install(context.Background(), Deps{}, Options{Agents: []string{id}})
		p := assertCode(t, err, CodeAgentInvalid)
		if p.Category != protocol.CategoryUsage {
			t.Fatal(p)
		}
	}
	for _, id := range strings.Fields(agentIDs) {
		if _, err := Agents([]string{id}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	got, err := Agents([]string{"pi", "codex", "pi"})
	if err != nil || !reflect.DeepEqual(got, []string{"pi", "codex"}) {
		t.Fatalf("%v %v", got, err)
	}
}

func TestDocumentAndPrepareFailures(t *testing.T) {
	for _, kind := range []string{"read", "metadata", "prepare"} {
		t.Run(kind, func(t *testing.T) {
			d := fixture(t, func(context.Context, install.Command) (install.Result, error) {
				t.Fatal("npx called")
				return install.Result{}, nil
			})
			if kind == "read" {
				d.Documents = func() (bundled.Documents, error) { return nil, errors.New("private path") }
			}
			if kind == "metadata" {
				d.Documents = func() (bundled.Documents, error) { return bundled.Documents{}, nil }
			}
			if kind == "prepare" {
				d.TempRoot = filepath.Join(d.TempRoot, "missing")
			}
			_, err := Install(context.Background(), d, Options{Agents: []string{"codex"}})
			assertCode(t, err, CodeInstallFailed)
		})
	}
}

func TestDiagnosticTailRedactsThenTruncates(t *testing.T) {
	res := install.Result{Stdout: []byte("\x1b[31mERROR\x1b[0m\nhttps://user:pass@example.test/private?sign=abcd\nAuthorization: Bearer hidden\nTOKEN=hidden\nvalue opaque-value\n"), Stderr: []byte(strings.Repeat("x", 50) + "\nlast line")}
	got := diagnosticTail(res, []string{"NPM_CONFIG=opaque-value"}, 1000)
	for _, secret := range []string{"user:pass", "hidden", "opaque-value", "sign=", "\x1b"} {
		if strings.Contains(got, secret) {
			t.Fatalf("leaked %s in %q", secret, got)
		}
	}
	if !strings.Contains(got, "ERROR") || !strings.Contains(got, "<redacted>") || !strings.HasSuffix(got, "last line") {
		t.Fatalf("tail=%q", got)
	}
	if got := diagnosticTail(res, nil, 9); got != "last line" {
		t.Fatalf("truncated tail=%q", got)
	}
}
