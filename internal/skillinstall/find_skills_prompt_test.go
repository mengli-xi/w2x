package skillinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/whistle/install"
)

func writeGlobalLock(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestDismissFindSkillsPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, document string
		mode           os.FileMode
		reason         string
		unchanged      bool
	}{
		{"already", `{"version":3,"skills":{},"dismissed":{"findSkillsPrompt":true}}`, 0644, "", true},
		{"missing-dismissed", `{"version":3,"skills":{}}`, 0600, "", false},
		{"null-dismissed", `{"version":3,"skills":{},"dismissed":null}`, 0600, "", false},
		{"preserve", `{"version":3.0,"skills":{"other":{"source":"owner/repo","hash":"same"}},"dismissed":{"otherPrompt":true,"findSkillsPrompt":false},"lastSelectedAgents":["codex"],"future":{"large":9007199254740993}}`, 0644, "", false},
		{"future-version", `{"version":4,"skills":{},"future":1}`, 0400, "", false},
		{"old-version", `{"version":2,"skills":{},"dismissed":{}}`, 0600, "unsupported-version", true},
		{"missing-version", `{"skills":{}}`, 0600, "unsupported-version", true},
		{"bad-json", `{"version":3,`, 0600, "invalid", true},
		{"null-skills", `{"version":3,"skills":null}`, 0600, "invalid", true},
		{"bad-dismissed", `{"version":3,"skills":{},"dismissed":[]}`, 0600, "invalid", true},
		{"duplicate", `{"version":3,"skills":{},"skills":{}}`, 0600, "invalid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".agents", ".skill-lock.json")
			original := []byte(tc.document)
			writeGlobalLock(t, path, original, tc.mode)
			stamp := time.Unix(1234567890, 0)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			warnings := dismissFindSkillsPrompt([]string{"HOME=" + home}, t.TempDir())
			if tc.reason == "" && len(warnings) != 0 || tc.reason != "" && (len(warnings) != 1 || warnings[0].Code != "SKILL_FIND_SKILLS_PROMPT_WARNING" || warnings[0].Details["reason"] != tc.reason) {
				t.Fatalf("warnings=%+v", warnings)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(path)
			if err != nil || after.Mode().Perm() != tc.mode {
				t.Fatalf("mode=%v err=%v", after, err)
			}
			if tc.unchanged {
				if !bytes.Equal(data, original) || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
					t.Fatal("unchanged lock was rewritten")
				}
				return
			}
			var old, new map[string]json.RawMessage
			if json.Unmarshal(original, &old) != nil || json.Unmarshal(data, &new) != nil {
				t.Fatal("invalid JSON")
			}
			for key, value := range old {
				if key == "dismissed" {
					continue
				}
				var a, b bytes.Buffer
				json.Compact(&a, value)
				json.Compact(&b, new[key])
				if !bytes.Equal(a.Bytes(), b.Bytes()) {
					t.Fatalf("changed field %s: %s -> %s", key, a.Bytes(), b.Bytes())
				}
			}
			var dismissed map[string]json.RawMessage
			if json.Unmarshal(new["dismissed"], &dismissed) != nil || string(dismissed["findSkillsPrompt"]) != "true" {
				t.Fatal(string(data))
			}
			if tc.name == "preserve" && string(dismissed["otherPrompt"]) != "true" {
				t.Fatal("lost another dismissal")
			}
		})
	}
}

func TestCreatePromptLockUsesUpstreamFormatAndPermissions(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".agents", ".skill-lock.json")
	if warnings := dismissFindSkillsPrompt([]string{"HOME=" + home}, home); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		Version   int
		Skills    map[string]json.RawMessage
		Dismissed map[string]bool
	}
	if json.Unmarshal(data, &lock) != nil || lock.Version != 3 || lock.Skills == nil || len(lock.Skills) != 0 || !lock.Dismissed["findSkillsPrompt"] {
		t.Fatal(string(data))
	}
	// 对拍当前进程 umask 下的 writeFile 默认权限，不在并行测试中改全局 umask。
	reference := filepath.Join(home, "reference")
	if err := os.WriteFile(reference, nil, 0666); err != nil {
		t.Fatal(err)
	}
	want, _ := os.Stat(reference)
	got, _ := os.Stat(path)
	if got.Mode().Perm() != want.Mode().Perm() {
		t.Fatalf("mode=%o want %o", got.Mode().Perm(), want.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("staging leak %v %v", entries, err)
	}
}

func TestPromptLockUsesInjectedXDGOnly(t *testing.T) {
	for _, relative := range []bool{false, true} {
		t.Run(map[bool]string{false: "absolute", true: "relative"}[relative], func(t *testing.T) {
			host, home, cwd := t.TempDir(), t.TempDir(), t.TempDir()
			t.Setenv("XDG_STATE_HOME", host)
			t.Setenv("HOME", host)
			state := t.TempDir()
			want := filepath.Join(state, "skills", ".skill-lock.json")
			if relative {
				state = "state"
				want = filepath.Join(cwd, state, "skills", ".skill-lock.json")
			}
			if warnings := dismissFindSkillsPrompt([]string{"HOME=" + home, "XDG_STATE_HOME=" + state}, cwd); len(warnings) != 0 {
				t.Fatal(warnings)
			}
			if _, err := os.Stat(want); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{filepath.Join(home, ".agents"), filepath.Join(host, "skills"), filepath.Join(host, ".agents")} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("touched uninjected path %s: %v", path, err)
				}
			}
		})
	}
}

func TestPromptLockRejectsSymlinkAndConcurrentCreate(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".agents", ".skill-lock.json")
	target := filepath.Join(home, "other.json")
	data := []byte(`{"version":3,"skills":{}}`)
	writeGlobalLock(t, target, data, 0600)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if warnings := dismissFindSkillsPrompt([]string{"HOME=" + home}, home); len(warnings) != 1 || warnings[0].Details["reason"] != "read-failed" {
		t.Fatal(warnings)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, data) {
		t.Fatal("changed symlink target")
	}
	if warnings := createPromptLock(filepath.Dir(path), path, []byte("replacement")); len(warnings) != 1 {
		t.Fatal(warnings)
	}
	if link, err := os.Readlink(path); err != nil || link != target {
		t.Fatalf("overwrote concurrent target %s %v", link, err)
	}
}

// TestPromptDismissalIsWiredBeforeInteractiveAdd 覆盖真实 Install 分流与 warning 回执，不只测 JSON helper。
func TestPromptDismissalIsWiredBeforeInteractiveAdd(t *testing.T) {
	for _, kind := range []string{"interactive", "broken", "write-failed", "explicit"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".agents", ".skill-lock.json")
			original := []byte(`{"version":3,"skills":{},"dismissed":{"findSkillsPrompt":false}}`)
			if kind == "broken" {
				original = []byte("broken")
			}
			writeGlobalLock(t, path, original, 0644)
			if kind == "write-failed" {
				if err := os.Chmod(filepath.Dir(path), 0500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(filepath.Dir(path), 0700) })
			}
			var source string
			d := fixture(t, func(_ context.Context, c install.Command) (install.Result, error) {
				if c.Args[2] == "add" {
					source = c.Args[3]
					current, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if kind == "interactive" {
						var lock struct{ Dismissed map[string]bool }
						if json.Unmarshal(current, &lock) != nil || !lock.Dismissed["findSkillsPrompt"] {
							t.Fatal("add ran before dismissal")
						}
					} else if !bytes.Equal(current, original) {
						t.Fatal("changed broken or noninteractive lock")
					}
					return install.Result{Stdout: []byte(successOutput)}, nil
				}
				if len(c.Args) == 4 {
					return install.Result{Stdout: []byte("[]")}, nil
				}
				raw, _ := json.Marshal([]listedSkill{{Name: "use-w2x", Scope: "global", Source: source, SourceType: "local", Agents: []string{"Codex"}}})
				return install.Result{Stdout: raw}, nil
			})
			d.Env = []string{"HOME=" + home}
			d.IsTerminal = func(any) bool { return true }
			options := Options{Stdin: strings.NewReader(""), Stderr: &bytes.Buffer{}}
			if kind == "explicit" {
				options.Agents = []string{"codex"}
			}
			out, err := Install(context.Background(), d, options)
			if err != nil || out.Scope != "global" {
				t.Fatalf("out=%+v err=%v", out, err)
			}
			if kind == "broken" || kind == "write-failed" {
				if len(out.Warnings) != 1 || out.Warnings[0].Code != "SKILL_FIND_SKILLS_PROMPT_WARNING" {
					t.Fatal(out.Warnings)
				}
			} else if len(out.Warnings) != 0 {
				t.Fatal(out.Warnings)
			}
		})
	}
}
