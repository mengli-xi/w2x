package skillinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/whistle/install"
)

func TestTerminalSelectionBeforeEffects(t *testing.T) {
	for _, terminals := range [][2]bool{{false, false}, {true, false}, {false, true}} {
		stdin, stderr := strings.NewReader(""), &bytes.Buffer{}
		d := Deps{IsTerminal: func(stream any) bool {
			if stream == stdin {
				return terminals[0]
			}
			if stream == stderr {
				return terminals[1]
			}
			t.Fatal("unexpected stream")
			return false
		}}
		_, err := Install(context.Background(), d, Options{Stdin: stdin, Stderr: stderr})
		if p := assertCode(t, err, CodeAgentRequired); p.Category != protocol.CategoryUsage || !strings.Contains(p.Hints[0].Message, "--agent claude-code --agent codex") {
			t.Fatal(p)
		}
	}
	_, err := Install(context.Background(), Deps{}, Options{Project: true})
	assertCode(t, err, CodeScopeInvalid)
}

func TestTerminalFileBoundary(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "file")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) || isTerminal(&bytes.Buffer{}) || isTerminal(nil) {
		t.Fatal("non-terminal accepted")
	}
	f.Close()
	if isTerminal(f) {
		t.Fatal("closed file accepted")
	}
	// /dev/null 是字符设备但不支持 termios；不能据此进入不可见的交互。
	dev, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	if isTerminal(dev) {
		t.Fatal("/dev/null accepted as terminal")
	}
	// 只注入终端端口，任何预检、cwd 读取或写盘都会暴露为未初始化依赖。
	_, err = Install(context.Background(), Deps{IsTerminal: isTerminal}, Options{Stdin: dev, Stderr: dev})
	assertCode(t, err, CodeAgentRequired)
}

func TestInteractiveWiringVerificationAndCancellation(t *testing.T) {
	for _, kind := range []string{"project", "global", "not-found", "other-source", "verify-exit", "verify-json", "verify-start", "cancel-verify-exit", "cancel-verify-json", "cancel-verify-start", "cancel-verify-global", "npx-exit", "npx-start", "cancel", "context-cancel", "interrupt-exit", "interrupt-signal", "scan-spinner-cancel", "install-spinner-cancel"} {
		t.Run(kind, func(t *testing.T) {
			input, terminal := strings.NewReader("selection"), &bytes.Buffer{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var source, cwd string
			checks := 0
			d := fixture(t, func(runCtx context.Context, c install.Command) (install.Result, error) {
				if c.Dir != cwd {
					t.Fatalf("dir=%q want %q", c.Dir, cwd)
				}
				if c.Args[2] == "add" {
					source = c.Args[3]
					if !reflect.DeepEqual(c.Args, []string{"--yes", "skills@1.7.4", "add", source, "--skill", "use-w2x"}) || c.Stdin != input || c.Stdout != terminal || c.Stderr != terminal || !c.CaptureTail {
						t.Fatalf("interactive=%+v", c)
					}
					if _, ok := runCtx.Deadline(); ok {
						t.Fatal("interaction has total timeout")
					}
					if kind == "context-cancel" {
						cancel()
						if _, e := os.Stat(source); e != nil {
							t.Fatal(e)
						}
						return install.Result{}, ctx.Err()
					}
					if kind == "interrupt-exit" {
						return install.Result{ExitCode: 130}, nil
					}
					if kind == "interrupt-signal" {
						return install.Result{ExitCode: -1, Interrupted: true}, nil
					}
					if kind == "npx-exit" {
						return install.Result{ExitCode: 7}, nil
					}
					if kind == "npx-start" {
						return install.Result{}, errors.New("private error")
					}
					if kind == "cancel" || strings.HasPrefix(kind, "cancel-verify-") {
						return install.Result{Stdout: []byte("\x1b[31mInstallation cancelled\x1b[0m\n")}, nil
					}
					if kind == "scan-spinner-cancel" || kind == "install-spinner-cancel" {
						stage := "Discovering skills…"
						if kind == "install-spinner-cancel" {
							stage = "Installing skills…"
							if err := os.WriteFile(filepath.Join(cwd, "partial-install"), []byte("already written"), 0600); err != nil {
								t.Fatal(err)
							}
						}
						return install.Result{Stdout: []byte("\x1b[?25l│\n◒  " + stage + "\x1b[1G\x1b[0J\x1b[32m◇\x1b[39m  Canceled\r\n\x1b[?25h")}, nil
					}
					c.Stdout.Write([]byte("PROMPT"))
					c.Stderr.Write([]byte("DIAGNOSTIC"))
					return install.Result{}, nil
				}
				checks++
				if _, ok := runCtx.Deadline(); !ok {
					t.Fatal("verification unbounded")
				}
				if c.Stdin != nil || c.Stdout != nil || c.Stderr != nil {
					t.Fatal("list leaked terminal IO")
				}
				scope := "project"
				want := []string{"--yes", "skills@1.7.4", "list", "--json"}
				if checks == 2 {
					scope = "global"
					want = append(want, "-g")
				}
				if !reflect.DeepEqual(c.Args, want) {
					t.Fatalf("list=%q", c.Args)
				}
				if kind == "cancel-verify-global" && checks == 2 {
					return install.Result{ExitCode: 1}, nil
				}
				switch kind {
				case "verify-exit", "cancel-verify-exit":
					return install.Result{ExitCode: 1}, nil
				case "verify-json", "cancel-verify-json":
					return install.Result{Stdout: []byte("broken")}, nil
				case "verify-start", "cancel-verify-start":
					return install.Result{}, errors.New("private error")
				}
				entries := []listedSkill{}
				if kind == scope || kind == "other-source" {
					relative, _ := filepath.Rel(cwd, source)
					if scope == "global" {
						relative = source
					}
					if kind == "other-source" {
						relative = "../old-source"
					}
					entries = append(entries, listedSkill{Name: "use-w2x", Scope: scope, Agents: []string{"Claude Code", "Codex"}, Source: relative, SourceType: "local"})
				}
				raw, _ := json.Marshal(entries)
				return install.Result{Stdout: raw}, nil
			})
			d.IsTerminal = func(any) bool { return true }
			d.Env = append(d.Env, "XDG_STATE_HOME="+d.TempRoot)
			cwd, _ = d.WorkDir()
			out, err := Install(ctx, d, Options{Stdin: input, Stderr: terminal})
			switch kind {
			case "project", "global":
				if err != nil || out.Scope != kind || out.Cwd != cwd || len(out.Agents) != 0 || !reflect.DeepEqual(out.AgentDisplayNames, []string{"Claude Code", "Codex"}) || checks != 2 {
					t.Fatalf("out=%+v err=%v checks=%d", out, err, checks)
				}
				if terminal.String() != "PROMPTDIAGNOSTIC" {
					t.Fatal(terminal.String())
				}
			case "cancel", "interrupt-exit", "scan-spinner-cancel", "install-spinner-cancel":
				if !errors.Is(err, context.Canceled) || checks != 2 {
					t.Fatalf("err=%v checks=%d", err, checks)
				}
			case "context-cancel", "interrupt-signal":
				if !errors.Is(err, context.Canceled) || checks != 0 {
					t.Fatalf("err=%v checks=%d", err, checks)
				}
			default:
				p := assertCode(t, err, CodeInstallFailed)
				stage, wantChecks := "verify-result", 2
				switch {
				case kind == "cancel-verify-global":
					stage = "verify-global"
				case strings.Contains(kind, "verify-"):
					stage, wantChecks = "verify-project", 1
				case strings.HasPrefix(kind, "npx-"):
					stage = "npx"
				}
				if p.Details["stage"] != stage || checks != wantChecks {
					t.Fatalf("details=%v checks=%d", p.Details, checks)
				}
				if kind == "npx-exit" && p.Details["exitCode"] != 7 {
					t.Fatal(p.Details)
				}
			}
			if kind == "scan-spinner-cancel" || kind == "install-spinner-cancel" {
				p := assertCode(t, err, protocol.CodeCancelled)
				if !strings.Contains(p.Message, "some agents may already be installed") || len(p.Hints) == 0 {
					t.Fatalf("cancellation=%+v", p)
				}
			}
			if kind == "install-spinner-cancel" {
				if raw, err := os.ReadFile(filepath.Join(cwd, "partial-install")); err != nil || string(raw) != "already written" {
					t.Fatalf("partial install changed: %s %v", raw, err)
				}
			}
			if source == "" {
				t.Fatal("add not called")
			}
			if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("source not cleaned")
			}
		})
	}
}

func TestProjectArgvAndReceiptScope(t *testing.T) {
	for _, valid := range []bool{true, false} {
		d := fixture(t, func(_ context.Context, c install.Command) (install.Result, error) {
			want := []string{"--yes", "skills@1.7.4", "add", c.Args[3], "--agent", "codex", "--skill", "use-w2x", "--yes", "--json"}
			if !reflect.DeepEqual(c.Args, want) || c.Dir == c.Args[3] {
				t.Fatalf("command=%+v", c)
			}
			output := strings.ReplaceAll(successOutput, "global", "project")
			if !valid {
				output = successOutput
			}
			return install.Result{Stdout: []byte(output)}, nil
		})
		out, err := Install(context.Background(), d, Options{Agents: []string{"codex"}, Project: true})
		if valid {
			if err != nil || out.Scope != "project" {
				t.Fatalf("out=%+v err=%v", out, err)
			}
		} else {
			assertCode(t, err, CodeInstallFailed)
		}
	}
}
