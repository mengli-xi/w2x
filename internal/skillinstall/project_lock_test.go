package skillinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/whistle/install"
)

func TestProjectLockCleanupPreservesOtherData(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(map[bool]string{false: "other-fields", true: "empty"}[empty], func(t *testing.T) {
			cwd := t.TempDir()
			source := filepath.Join(cwd, "temporary")
			os.Mkdir(source, 0700)
			entry := `{"source":"./temporary/../temporary","sourceType":"local","future":true}`
			skills := `{"use-w2x":` + entry + `}`
			if !empty {
				skills = `{"keep":{"source":"owner/repo","sourceType":"github","hash":"unchanged","unknown":{"x":3}},"use-w2x":` + entry + `}`
			}
			original := `{"version":1,"mirror":` + skills + `,"skills":` + skills + `,"future":{"large":9007199254740993,"html":"<tag>","escaped":"\u0041"}}`
			path := filepath.Join(cwd, "skills-lock.json")
			if err := os.WriteFile(path, []byte(original), 0644); err != nil {
				t.Fatal(err)
			}
			if warnings := cleanProjectLock(cwd, source); len(warnings) != 0 {
				t.Fatal(warnings)
			}
			updated, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(updated, []byte("{\n  \"version\": 1,")) || !bytes.HasSuffix(updated, []byte("\n")) || bytes.HasSuffix(updated, []byte("\n\n")) {
				t.Fatalf("format=%s", updated)
			}
			var actual, previous map[string]json.RawMessage
			json.Unmarshal(updated, &actual)
			json.Unmarshal([]byte(original), &previous)
			for _, key := range []string{"version", "mirror", "future"} {
				var a, b bytes.Buffer
				json.Compact(&a, actual[key])
				json.Compact(&b, previous[key])
				if !bytes.Equal(a.Bytes(), b.Bytes()) {
					t.Fatalf("%s changed: %s != %s", key, a.Bytes(), b.Bytes())
				}
			}
			var entries map[string]json.RawMessage
			json.Unmarshal(actual["skills"], &entries)
			if _, ok := entries["use-w2x"]; ok {
				t.Fatal("stale entry remains")
			}
			if empty {
				if len(entries) != 0 || !bytes.Contains(updated, []byte(`"skills": {}`)) {
					t.Fatal(string(updated))
				}
			} else {
				if len(entries) != 1 || !strings.Contains(string(entries["keep"]), `"hash": "unchanged"`) {
					t.Fatal(string(updated))
				}
			}
		})
	}
}

// TestProjectLockCleanupPreservesPermissions 项目 lock 保持原普通权限，不把共享文件收紧或私有文件放宽。
func TestProjectLockCleanupPreservesPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0644, 0640, 0600, 0400} {
		t.Run(mode.String(), func(t *testing.T) {
			cwd := t.TempDir()
			path := filepath.Join(cwd, "skills-lock.json")
			if err := os.WriteFile(path, []byte(`{"version":1,"skills":{"use-w2x":{"source":"./temporary","sourceType":"local"}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if warnings := cleanProjectLock(cwd, filepath.Join(cwd, "temporary")); len(warnings) != 0 {
				t.Fatal(warnings)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Fatalf("mode=%o want %o", info.Mode().Perm(), mode)
			}
			raw, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(raw, []byte(`"skills": {}`)) {
				t.Fatalf("lock=%s err=%v", raw, err)
			}
		})
	}
}

func TestProjectLockWarningsLeaveFileUnchanged(t *testing.T) {
	for _, tc := range []struct{ name, raw, reason string }{
		{"missing", "", "missing"},
		{"bad-json", "{bad", "invalid"},
		{"duplicate", `{"skills":{},"skills":{}}`, "invalid"},
		{"null", `null`, "invalid"},
		{"bad-skills", `{"skills":[]}`, "invalid"},
		{"entry-missing", `{"version":1,"skills":{"other":{"source":"untouched"}}}`, "entry-missing"},
		{"mismatch", `{"version":1,"skills":{"use-w2x":{"source":"../previous","sourceType":"local"}}}`, "source-mismatch"},
		{"not-local", `{"skills":{"use-w2x":{"source":"./temporary","sourceType":"github"}}}`, "source-mismatch"},
		{"bad-entry", `{"skills":{"use-w2x":{"source":123,"sourceType":"local"}}}`, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			path := filepath.Join(cwd, "skills-lock.json")
			if tc.raw != "" {
				if err := os.WriteFile(path, []byte(tc.raw), 0644); err != nil {
					t.Fatal(err)
				}
			}
			warnings := cleanProjectLock(cwd, filepath.Join(cwd, "temporary"))
			if len(warnings) != 1 || warnings[0].Code != "SKILL_PROJECT_LOCK_CLEANUP_WARNING" || warnings[0].Details["reason"] != tc.reason {
				t.Fatal(warnings)
			}
			raw, err := os.ReadFile(path)
			if tc.raw == "" {
				if !os.IsNotExist(err) {
					t.Fatal(err)
				}
			} else if err != nil || string(raw) != tc.raw {
				t.Fatalf("file changed: %s %v", raw, err)
			}
		})
	}
}

func TestProjectLockDoesNotFollowSymlink(t *testing.T) {
	cwd := t.TempDir()
	target := filepath.Join(cwd, "other.json")
	original := []byte(`{"skills":{"use-w2x":{"source":"./temporary","sourceType":"local"}}}`)
	if err := os.WriteFile(target, original, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(cwd, "skills-lock.json")); err != nil {
		t.Fatal(err)
	}
	warnings := cleanProjectLock(cwd, filepath.Join(cwd, "temporary"))
	updated, _ := os.ReadFile(target)
	if len(warnings) != 1 || warnings[0].Details["reason"] != "read-failed" || !bytes.Equal(original, updated) {
		t.Fatalf("warnings=%v file=%s", warnings, updated)
	}
}

// TestProjectLockCleanupThroughInstall 覆盖两个真实用例分支，核对完成前不能清除 list 所需的 source。
func TestProjectLockCleanupThroughInstall(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interactive bool
		result      install.Result
		warning     bool
	}{
		{name: "explicit"},
		{name: "interactive", interactive: true},
		{name: "canceled-exit-zero", interactive: true, result: install.Result{Stdout: []byte("\x1b[31m■\x1b[39m  Canceled\n")}, warning: true},
		{name: "canceled-exit-one", interactive: true, result: install.Result{ExitCode: 1, Stderr: []byte("Failed to clone repository\nInstallation failed\n■  Canceled\n")}, warning: true},
		{name: "cancelled", interactive: true, result: install.Result{Stdout: []byte("Installation cancelled")}, warning: true},
		{name: "exit-130", interactive: true, result: install.Result{ExitCode: 130}, warning: true},
		{name: "failed-exit-zero", interactive: true, result: install.Result{Stderr: []byte("\x1b[31mInstallation failed\x1b[0m\n")}, warning: true},
		{name: "exit-one", interactive: true, result: install.Result{ExitCode: 1}, warning: true},
		{name: "ordinary-canceled-log", interactive: true, result: install.Result{Stdout: []byte("Previously Canceled operation")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interactive := tc.interactive
			var source, cwd string
			checks := 0
			d := fixture(t, func(_ context.Context, c install.Command) (install.Result, error) {
				if c.Args[2] == "add" {
					source = c.Args[3]
					relative, _ := filepath.Rel(cwd, source)
					raw, _ := json.Marshal(map[string]any{"version": 1, "skills": map[string]any{"use-w2x": map[string]any{"source": relative, "sourceType": "local"}, "keep": map[string]any{"source": "owner/repo", "sourceType": "github"}}})
					if err := os.WriteFile(filepath.Join(cwd, "skills-lock.json"), raw, 0644); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(filepath.Join(cwd, "skills-lock.json"), 0644); err != nil {
						t.Fatal(err)
					}
					if interactive {
						return tc.result, nil
					}
					return install.Result{Stdout: []byte(strings.ReplaceAll(successOutput, "global", "project"))}, nil
				}
				checks++
				raw, _ := os.ReadFile(filepath.Join(cwd, "skills-lock.json"))
				if !bytes.Contains(raw, []byte("use-w2x")) {
					t.Fatal("lock pruned before verification")
				}
				if checks == 2 {
					return install.Result{Stdout: []byte("[]")}, nil
				}
				raw, _ = json.Marshal([]listedSkill{{Name: "use-w2x", Scope: "project", Agents: []string{"Codex"}, Source: source, SourceType: "local"}})
				return install.Result{Stdout: raw}, nil
			})
			cwd, _ = d.WorkDir()
			d.Env = append(d.Env, "XDG_STATE_HOME="+d.TempRoot)
			d.IsTerminal = func(any) bool { return true }
			options := Options{Agents: []string{"codex"}, Project: true}
			if interactive {
				options = Options{Stdin: strings.NewReader(""), Stderr: &bytes.Buffer{}}
			}
			out, err := Install(context.Background(), d, options)
			if err != nil || out.Scope != "project" {
				t.Fatalf("out=%+v err=%v", out, err)
			}
			if tc.warning {
				if len(out.Warnings) != 1 || out.Warnings[0].Code != "SKILL_INSTALLER_REPORTED_ERROR" || !strings.Contains(out.Warnings[0].Message, "use-w2x is installed") || !strings.Contains(out.Warnings[0].Message, "skills CLI output above") {
					t.Fatalf("warnings=%+v", out.Warnings)
				}
			} else if len(out.Warnings) != 0 {
				t.Fatal(out.Warnings)
			}
			raw, _ := os.ReadFile(filepath.Join(cwd, "skills-lock.json"))
			var lock struct{ Skills map[string]json.RawMessage }
			json.Unmarshal(raw, &lock)
			if len(lock.Skills) != 1 || lock.Skills["keep"] == nil {
				t.Fatal(string(raw))
			}
			info, err := os.Stat(filepath.Join(cwd, "skills-lock.json"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0644 {
				t.Fatalf("project lock mode=%o want 644", info.Mode().Perm())
			}
			if interactive && checks != 2 {
				t.Fatal(checks)
			}
			if _, err := os.Stat(source); !os.IsNotExist(err) {
				t.Fatal("source remains")
			}
		})
	}
}

func TestSourceNormalization(t *testing.T) {
	cwd := t.TempDir()
	source := filepath.Join(cwd, "source")
	os.Mkdir(source, 0700)
	alias := filepath.Join(cwd, "alias")
	if err := os.Symlink(source, alias); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{source, "./source/../source", alias} {
		if !sameSource(cwd, input, source) {
			t.Fatal(input)
		}
	}
	for _, input := range []string{"", "../other"} {
		if sameSource(cwd, input, source) {
			t.Fatal(input)
		}
	}
}
