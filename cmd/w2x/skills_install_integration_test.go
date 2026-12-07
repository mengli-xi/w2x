//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"w2x/internal/buildinfo"
	"w2x/internal/skillinstall"
	"w2x/internal/whistle/install"
	bundled "w2x/skills"
)

// TestIntegrationSkillsInstallNPX 通过真实二进制和 npx 装薄入口，再用上游 remove 卸载。
// 只在显式授权时联网；HOME/cache/workspace/WHISTLE_PATH 和全部路径覆盖变量都隔离到 /tmp。
func TestIntegrationSkillsInstallNPX(t *testing.T) {
	if os.Getenv("W2X_TEST_SKILLS_NPX") != "1" {
		t.Skip("set W2X_TEST_SKILLS_NPX=1 to allow skills@1.7.4 and its runtime dependencies to download into a temporary npm cache")
	}
	root, err := os.MkdirTemp("/tmp", "wsi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	binary := filepath.Join(root, "w2x")
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	buildArgs := []string{"build", "-o", binary}
	if buildinfo.Flavor == buildinfo.FlavorPersonal {
		buildArgs = append(buildArgs, "-tags", "personal")
	}
	buildArgs = append(buildArgs, ".")
	build, err := (install.ExecRunner{}).Run(ctx, install.Command{Path: goPath, Args: buildArgs, Env: append(os.Environ(), "GOFLAGS=", "GOPROXY=off"), CaptureTail: true})
	if err != nil || build.ExitCode != 0 {
		t.Fatalf("build exit=%d err=%v stderr=%s", build.ExitCode, err, build.Stderr)
	}
	home := filepath.Join(root, "h")
	work := filepath.Join(root, "w")
	for _, p := range []string{home, work} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// 环境不继承可能指向用户配置的变量；只保留运行 npx 所需的 PATH。
	path := os.Getenv("PATH")
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		t.Setenv(key, "")
	}
	for key, value := range map[string]string{"PATH": path, "HOME": home, "WHISTLE_PATH": filepath.Join(root, "wh"), "TMPDIR": root, "npm_config_cache": filepath.Join(home, ".npm"), "npm_config_userconfig": filepath.Join(home, ".npmrc"), "npm_config_globalconfig": filepath.Join(home, "global-npmrc"), "DISABLE_TELEMETRY": "1", "DO_NOT_TRACK": "1"} {
		t.Setenv(key, value)
	}
	t.Chdir(work)
	runtime := install.DefaultDeps()
	npx := install.FindExecutable(runtime, "npx")
	if npx == "" {
		t.Fatal("npx is required for the explicitly enabled smoke test")
	}
	installed, err := runtime.Runner.Run(ctx, install.Command{Path: binary, Args: []string{"skills", "install"}, Dir: work, Env: os.Environ(), CaptureTail: true})
	if err != nil || installed.ExitCode != 0 {
		t.Fatalf("install exit=%d err=%v stdout=%s stderr=%s", installed.ExitCode, err, installed.Stdout, installed.Stderr)
	}
	stdout := installed.Stdout
	if len(installed.Stderr) != 0 {
		t.Fatalf("unexpected stderr: %s", installed.Stderr)
	}
	var envelope struct {
		OK   bool                 `json:"ok"`
		Data skillinstall.Outcome `json:"data"`
	}
	if err := json.Unmarshal(stdout, &envelope); err != nil || !envelope.OK || envelope.Data.Skill != "use-w2x" || envelope.Data.SkillsCLIVersion != "1.7.4" || !reflect.DeepEqual(envelope.Data.Agents, []string{"claude-code", "codex"}) {
		t.Fatalf("invalid stdout: %s (%v)", stdout, err)
	}
	docs, _ := bundled.Load()
	want, _ := bundled.EntryPoint(docs)
	canonical := filepath.Join(home, ".agents", "skills", "use-w2x")
	claude := filepath.Join(home, ".claude", "skills", "use-w2x")
	for _, p := range []string{canonical, claude} {
		raw, err := os.ReadFile(filepath.Join(p, "SKILL.md"))
		if err != nil || !bytes.Equal(raw, want) {
			t.Fatalf("entry %s differs: %v", p, err)
		}
		files, err := os.ReadDir(p)
		if err != nil || len(files) != 1 {
			t.Fatalf("not a thin entry: %s %v", p, err)
		}
	}
	realCanonical, err := filepath.EvalSymlinks(canonical)
	if err != nil {
		t.Fatal(err)
	}
	realClaude, err := filepath.EvalSymlinks(claude)
	if err != nil || realClaude != realCanonical {
		t.Fatalf("Claude link does not resolve to canonical: %s %v", realClaude, err)
	}
	if info, err := os.Lstat(canonical); err != nil || !info.IsDir() {
		t.Fatalf("canonical is not a real directory: %v", err)
	}
	if matches, _ := filepath.Glob(filepath.Join(root, "w2x-skill-*")); len(matches) != 0 {
		t.Fatalf("source remains: %v", matches)
	}
	lockPath := filepath.Join(home, ".agents", ".skill-lock.json")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("global lock missing: %v", err)
	}
	t.Log("canonical: <HOME>/.agents/skills/use-w2x; Claude symlink resolves there; lock: <HOME>/.agents/.skill-lock.json; stdout: one w2x envelope")
	// 缓存里的实际包清单只报名字，留作外部运行时依赖下载的审计证据。
	names := map[string]bool{}
	filepath.WalkDir(filepath.Join(home, ".npm", "_npx"), func(p string, e os.DirEntry, err error) error {
		if err == nil && e.Name() == "package.json" && strings.Contains(p, "node_modules/") {
			raw, _ := os.ReadFile(p)
			var pkg struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &pkg) == nil && pkg.Name != "" {
				names[pkg.Name] = true
			}
		}
		return nil
	})
	t.Logf("npm packages (%d): %v", len(names), names)
	res, err := runtime.Runner.Run(ctx, install.Command{Path: npx, Args: []string{"--yes", "skills@1.7.4", "remove", "use-w2x", "-g", "-y"}, Dir: work, Env: os.Environ(), CaptureTail: true})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("remove exit=%d err=%v stdout=%s stderr=%s", res.ExitCode, err, res.Stdout, res.Stderr)
	}
	for _, p := range []string{canonical, claude} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("remove left %s: %v", p, err)
		}
	}
}
