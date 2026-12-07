package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/whistle/install"
)

// runnerFunc 让测试用函数实现 install.Runner。
type runnerFunc func(ctx context.Context, cmd install.Command) (install.Result, error)

func (f runnerFunc) Run(ctx context.Context, cmd install.Command) (install.Result, error) {
	return f(ctx, cmd)
}

// fakeBin 在临时目录里放可执行占位文件，让 PATH 查找走真实文件系统但不执行真实程序。
func fakeBin(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// writeWhistlePackage 在 dir 里落一份可校验的 whistle 安装，模拟 npm ci 的产物。
func writeWhistlePackage(dir, version, starting string) error {
	files := map[string]string{
		filepath.Join(dir, "node_modules", "whistle", "package.json"): fmt.Sprintf(
			`{"name":"whistle","version":%q,"bin":{"w2":"bin/whistle.js"},"engines":{"node":">= 8.8"}}`, version),
		filepath.Join(dir, "node_modules", "whistle", "bin", "whistle.js"): "#!/usr/bin/env node\n",
		filepath.Join(dir, "node_modules", "whistle", "index.js"):          "module.exports = {};\n",
		filepath.Join(dir, "node_modules", "whistle", "node_modules", "starting", "package.json"): fmt.Sprintf(
			`{"name":"starting","version":%q}`, starting),
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// fakeRunner 只会回答 node --version 和 npm ci；其他调用直接失败，测试因此不会真的联网或跑 npm。
func fakeRunner(t *testing.T, nodeVersion, version, starting string) install.Runner {
	return runnerFunc(func(_ context.Context, cmd install.Command) (install.Result, error) {
		switch filepath.Base(cmd.Path) {
		case "node":
			return install.Result{ExitCode: 0, Stdout: []byte(nodeVersion + "\n")}, nil
		case "npm":
			if err := writeWhistlePackage(cmd.Dir, version, starting); err != nil {
				return install.Result{}, err
			}
			return install.Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected executable: %s", cmd.Path)
			return install.Result{}, errors.New("unreachable")
		}
	})
}

// testDeps 用临时 home 与临时 bin 组成可重复的 Deps，不依赖本机 node/npm/Whistle。
func testDeps(t *testing.T, runner install.Runner, bins ...string) install.Deps {
	t.Helper()
	// 产品代码对路径做 realpath；macOS 的默认临时目录 /var/folders 是 /private/var/folders 的符号链接，
	// 期望值不先 realpath 就会在这类环境里误报失败。
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := fakeBin(t, bins...)
	return install.Deps{
		Home: home,
		LookupEnv: func(key string) (string, bool) {
			if key == "PATH" {
				return path, true
			}
			return "", false
		},
		Platform: "darwin",
		Files:    install.OSFiles{},
		Runner:   runner,
	}
}

// runCLI 通过 cli.Run 执行 setup，覆盖参数解析、格式决策和 envelope 输出。
func runCLI(t *testing.T, deps install.Deps, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = cli.Run(context.Background(), cli.Env{
		Stdin:     strings.NewReader(""),
		Stdout:    &out,
		Stderr:    &errBuf,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, args, cli.Spec{Modules: []cli.Module{Module(deps)}})
	return code, out.String(), errBuf.String()
}

func decodeJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("not JSON: %q: %v", raw, err)
	}
	return m
}

func TestSetupInstallsThenReportsInstallation(t *testing.T) {
	deps := testDeps(t, fakeRunner(t, "v24.10.0", "2.10.9", "8.0.3"), "npm", "node")
	code, stdout, stderr := runCLI(t, deps, "setup")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	envelope := decodeJSON(t, stdout)
	if envelope["ok"] != true {
		t.Fatalf("envelope = %v", envelope)
	}
	command := envelope["command"].(map[string]any)
	if command["id"] != "setup" || command["dataVersion"] != float64(1) {
		t.Fatalf("command = %v", command)
	}
	data := envelope["data"].(map[string]any)
	whistle := data["whistle"].(map[string]any)
	node := data["node"].(map[string]any)
	packageRoot := filepath.Join(deps.Home, ".w2x", "go-v1", "runtime", "whistle", "2.10.9", "node_modules", "whistle")
	if data["changed"] != true {
		t.Fatalf("changed = %v", data["changed"])
	}
	if whistle["version"] != "2.10.9" || whistle["startingVersion"] != "8.0.3" ||
		whistle["source"] != "managed" || whistle["packageRoot"] != packageRoot {
		t.Fatalf("whistle = %v", whistle)
	}
	if whistle["cliEntry"] != filepath.Join(packageRoot, "bin", "whistle.js") {
		t.Fatalf("cliEntry = %v", whistle["cliEntry"])
	}
	if node["version"] != "24.10.0" || !strings.HasSuffix(node["executable"].(string), string(filepath.Separator)+"node") {
		t.Fatalf("node = %v", node)
	}

	// 第二次运行必须什么都不做：manifest 与上次一致。
	code, stdout, stderr = runCLI(t, deps, "setup")
	if code != 0 || stderr != "" {
		t.Fatalf("second run: code=%d stderr=%q", code, stderr)
	}
	if changed := decodeJSON(t, stdout)["data"].(map[string]any)["changed"]; changed != false {
		t.Fatalf("second run changed = %v", changed)
	}
}

func TestSetupTextFormat(t *testing.T) {
	deps := testDeps(t, fakeRunner(t, "v24.10.0", "2.10.9", "8.0.3"), "npm", "node")
	code, stdout, stderr := runCLI(t, deps, "setup", "--format", "text")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 5 {
		t.Fatalf("stdout = %q", stdout)
	}
	if lines[0] != "changed: true" {
		t.Fatalf("first line = %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "whistle: 2.10.9 (starting 8.0.3, source managed)") {
		t.Fatalf("whistle line = %q", lines[1])
	}
	if !strings.HasPrefix(lines[4], "node: 24.10.0 (") {
		t.Fatalf("node line = %q", lines[4])
	}
}

func TestSetupReportsMissingNodeWithHint(t *testing.T) {
	// 只放 npm：安装能完成，但解析阶段找不到 Node，必须给出 NODE_NOT_FOUND 和恢复 hint。
	deps := testDeps(t, fakeRunner(t, "v24.10.0", "2.10.9", "8.0.3"), "npm")
	code, stdout, stderr := runCLI(t, deps, "setup")
	if code != 1 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	envelope := decodeJSON(t, stderr)
	errObject := envelope["error"].(map[string]any)
	if errObject["code"] != install.CodeNodeNotFound || errObject["category"] != "operational" {
		t.Fatalf("error = %v", errObject)
	}
	hints := envelope["hints"].([]any)
	if len(hints) != 1 || hints[0].(map[string]any)["code"] != "NODE_REQUIRED" {
		t.Fatalf("hints = %v", hints)
	}
}

func TestSetupReportsInstallFailure(t *testing.T) {
	// PATH 上没有 npm：安装阶段就该失败，且不回显 npm 的完整输出。
	deps := testDeps(t, fakeRunner(t, "v24.10.0", "2.10.9", "8.0.3"))
	code, stdout, stderr := runCLI(t, deps, "setup")
	if code != 1 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	envelope := decodeJSON(t, stderr)
	errObject := envelope["error"].(map[string]any)
	if errObject["code"] != install.CodeInstallFailed {
		t.Fatalf("error = %v", errObject)
	}
	details := errObject["details"].(map[string]any)
	if details["stage"] != "npm-not-found" {
		t.Fatalf("details = %v", details)
	}
}

func TestSetupRejectsUnexpectedArguments(t *testing.T) {
	deps := testDeps(t, fakeRunner(t, "v24.10.0", "2.10.9", "8.0.3"), "npm", "node")
	code, _, stderr := runCLI(t, deps, "setup", "extra")
	if code != 2 || decodeJSON(t, stderr)["error"].(map[string]any)["code"] != "CLI_ARGUMENT_INVALID" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	// 参数错误必须发生在任何副作用之前：私有目录不应被创建。
	if _, err := os.Stat(filepath.Join(deps.Home, ".w2x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup must not touch the filesystem on usage errors: %v", err)
	}
}

func TestSetupHelp(t *testing.T) {
	deps := testDeps(t, fakeRunner(t, "v24.10.0", "2.10.9", "8.0.3"), "npm", "node")
	code, stdout, stderr := runCLI(t, deps, "setup", "--help")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "w2x setup") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
