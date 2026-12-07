package install

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"w2x/internal/protocol"
)

// requireError 断言错误是期望的稳定 operational 错误并返回它。
func requireError(t *testing.T, err error, code string) *protocol.Error {
	t.Helper()
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *protocol.Error", err)
	}
	if pe.Code != code {
		t.Fatalf("code = %s, want %s (message: %s)", pe.Code, code, pe.Message)
	}
	if pe.Category != protocol.CategoryOperational {
		t.Fatalf("category = %s, want operational", pe.Category)
	}
	return pe
}

// pathWhistle 构造一份 PATH 上的 whistle 安装，并返回它的包根目录。
func pathWhistle(files *memFiles, version, starting string) string {
	root := "/p/lib/node_modules/whistle"
	files.addWhistle(root, version, starting)
	files.addExecutable("/p/bin/w2")
	files.real["/p/bin/w2"] = filepath.Join(root, "bin", "whistle.js")
	files.addExecutable("/node/bin/node")
	return root
}

func TestResolvePrefersManagedInstallation(t *testing.T) {
	files := newMemFiles()
	managed := managedPackageDir("/home/u", "2.10.9")
	files.addWhistle(managed, "2.10.9", "8.0.3")
	pathRoot := pathWhistle(files, "2.10.9", "8.0.3")

	installation, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	expected := Installation{
		Version:         "2.10.9",
		StartingVersion: "8.0.3",
		PackageRoot:     managed,
		CliEntry:        filepath.Join(managed, "bin", "whistle.js"),
		MainEntry:       filepath.Join(managed, "index.js"),
		NodeExecutable:  "/node/bin/node",
		NodeVersion:     "22.1.0",
		WhistleDataBase: "/home/u/.WhistleAppData",
		WhistleDataRoot: "/home/u/.WhistleAppData/.whistle",
		CustomDirsRoot:  "/home/u/.WhistleAppData/.whistle/custom_dirs",
		Source:          SourceManaged,
	}
	if installation != expected {
		t.Fatalf("installation = %+v\nwant %+v", installation, expected)
	}
	if installation.PackageRoot == pathRoot {
		t.Fatal("PATH installation must not win over the managed one")
	}
}

func TestResolveFallsBackToPath(t *testing.T) {
	files := newMemFiles()
	root := pathWhistle(files, "2.10.9", "8.0.3")
	installation, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v24.10.0", nil)))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if installation.Source != SourcePath || installation.PackageRoot != root {
		t.Fatalf("source/root = %s %s", installation.Source, installation.PackageRoot)
	}
	if installation.CliEntry != filepath.Join(root, "bin", "whistle.js") {
		t.Fatalf("cliEntry = %s (must be the realpath of bin.w2)", installation.CliEntry)
	}
	if installation.MainEntry != filepath.Join(root, "index.js") {
		t.Fatalf("mainEntry = %s", installation.MainEntry)
	}
}

func TestResolveWhistleDataBase(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"unset", map[string]string{}, "/home/u/.WhistleAppData"},
		{"empty", map[string]string{envWhistlePath: ""}, "/home/u/.WhistleAppData"},
		{"home prefix", map[string]string{envWhistlePath: "~/data"}, "/home/u/data"},
		{"fullwidth home prefix", map[string]string{envWhistlePath: "～/数据"}, "/home/u/数据"},
		{"absolute", map[string]string{envWhistlePath: "/abs/root"}, "/abs/root"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := newMemFiles()
			pathWhistle(files, "2.10.9", "8.0.3")
			env := map[string]string{"PATH": "/p/bin:/node/bin"}
			for k, v := range c.env {
				env[k] = v
			}
			installation, err := Resolve(context.Background(), testDeps(files, env, nodeRunner("v22.1.0", nil)))
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if installation.WhistleDataBase != c.want {
				t.Fatalf("dataBase = %s, want %s", installation.WhistleDataBase, c.want)
			}
			wantRoot := filepath.Join(c.want, ".whistle")
			if installation.WhistleDataRoot != wantRoot ||
				installation.CustomDirsRoot != filepath.Join(wantRoot, "custom_dirs") {
				t.Fatalf("data roots = %s / %s", installation.WhistleDataRoot, installation.CustomDirsRoot)
			}
		})
	}
}

func TestResolveAndInstallRequireUsableHome(t *testing.T) {
	files := newMemFiles()
	for _, home := range []string{"", "relative/home"} {
		deps := testDeps(files, map[string]string{"PATH": "/bin"}, nodeRunner("v22.1.0", nil))
		deps.Home = home
		_, err := Resolve(context.Background(), deps)
		requireError(t, err, CodeHomeInvalid)
		_, err = Install(context.Background(), deps)
		requireError(t, err, CodeHomeInvalid)
	}
}

func TestResolveNotInstalled(t *testing.T) {
	files := newMemFiles()
	files.addExecutable("/node/bin/node")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	pe := requireError(t, err, CodeNotInstalled)
	if len(pe.Hints) != 1 {
		t.Fatalf("hints = %+v", pe.Hints)
	}
	hint := pe.Hints[0]
	if hint.Command == nil || len(hint.Command.Argv) != 2 || hint.Command.Argv[0] != "w2x" || hint.Command.Argv[1] != "setup" {
		t.Fatalf("hint argv = %+v", hint.Command)
	}
	if hint.Kind != protocol.HintNextStep {
		t.Fatalf("hint kind = %s", hint.Kind)
	}
}

func TestResolveVersionNotInMatrix(t *testing.T) {
	files := newMemFiles()
	pathWhistle(files, "2.10.5", "8.0.3")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	pe := requireError(t, err, CodeVersionUnsupported)
	if pe.Details["version"] != "2.10.5" {
		t.Fatalf("details = %+v", pe.Details)
	}
	if len(pe.Hints) != 1 || pe.Hints[0].Command == nil {
		t.Fatalf("unsupported version must hint w2x setup: %+v", pe.Hints)
	}
}

func TestResolveStartingMismatch(t *testing.T) {
	files := newMemFiles()
	pathWhistle(files, "2.10.9", "8.0.7")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	pe := requireError(t, err, CodeAPIIncompatible)
	if pe.Details["startingVersion"] != "8.0.7" || pe.Details["expectedStartingVersion"] != "8.0.3" {
		t.Fatalf("details = %+v", pe.Details)
	}
}

func TestResolveBinW2Mismatch(t *testing.T) {
	files := newMemFiles()
	root := pathWhistle(files, "2.10.9", "8.0.3")
	// PATH 上的 w2 指向别的脚本：包内 bin.w2 与它不一致时必须失败，不能当成这份安装的入口。
	files.real["/p/bin/w2"] = "/p/bin/other-w2"
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	pe := requireError(t, err, CodeExecutableNotFound)
	if pe.Details["path"] != "/p/bin/other-w2" {
		t.Fatalf("details = %+v", pe.Details)
	}
	if root == "" {
		t.Fatal("fixture root must be set")
	}
}

func TestResolvePathW2NotOwnedByWhistle(t *testing.T) {
	files := newMemFiles()
	files.addExecutable("/p/bin/w2")
	files.addFile("/p/package.json", `{"name":"not-whistle","version":"1.0.0"}`)
	files.addExecutable("/node/bin/node")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	pe := requireError(t, err, CodeExecutableNotFound)
	if pe.Details["path"] != "/p/bin/w2" {
		t.Fatalf("details = %+v", pe.Details)
	}
}

func TestResolveRejectsUnsupportedArgvPath(t *testing.T) {
	files := newMemFiles()
	deps := testDeps(files, map[string]string{"PATH": "/node/bin"}, nodeRunner("v22.1.0", nil))
	deps.Home = "/home/u with space"
	managed := managedPackageDir(deps.Home, "2.10.9")
	files.addWhistle(managed, "2.10.9", "8.0.3")
	files.addExecutable("/node/bin/node")

	_, err := Resolve(context.Background(), deps)
	pe := requireError(t, err, CodeArgvPathUnsupported)
	if pe.Details["path"] != filepath.Join(managed, "bin", "whistle.js") {
		t.Fatalf("details = %+v", pe.Details)
	}
	if len(pe.Hints) != 1 || pe.Hints[0].Code != "WHISTLE_ARGV_PATH_CHANGE" {
		t.Fatalf("hints = %+v", pe.Hints)
	}
}

func TestResolveRejectsUnsupportedArgvNodePath(t *testing.T) {
	files := newMemFiles()
	managed := managedPackageDir("/home/u", "2.10.9")
	files.addWhistle(managed, "2.10.9", "8.0.3")
	files.addExecutable("/node bin/node")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/node bin"}, nodeRunner("v22.1.0", nil)))
	pe := requireError(t, err, CodeArgvPathUnsupported)
	if pe.Details["path"] != "/node bin/node" {
		t.Fatalf("details = %+v", pe.Details)
	}
}

func TestResolveNodeMissing(t *testing.T) {
	files := newMemFiles()
	managed := managedPackageDir("/home/u", "2.10.9")
	files.addWhistle(managed, "2.10.9", "8.0.3")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/bin"}, nodeRunner("v22.1.0", nil)))
	pe := requireError(t, err, CodeNodeNotFound)
	if len(pe.Hints) != 1 || pe.Hints[0].Code != "NODE_REQUIRED" {
		t.Fatalf("hints = %+v", pe.Hints)
	}
}

func TestResolveNodeTooLow(t *testing.T) {
	files := newMemFiles()
	managed := managedPackageDir("/home/u", "2.10.9")
	files.addWhistle(managed, "2.10.9", "8.0.3")
	files.addExecutable("/node/bin/node")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/node/bin"}, nodeRunner("v8.0.0", nil)))
	pe := requireError(t, err, CodeNodeVersionUnsupported)
	if pe.Details["version"] != "8.0.0" || pe.Details["required"] != "8.8.0" {
		t.Fatalf("details = %+v", pe.Details)
	}
}

func TestResolveNodeUnreadableVersion(t *testing.T) {
	files := newMemFiles()
	managed := managedPackageDir("/home/u", "2.10.9")
	files.addWhistle(managed, "2.10.9", "8.0.3")
	files.addExecutable("/node/bin/node")
	unreadable := runnerFunc(func(context.Context, Command) (Result, error) {
		return Result{ExitCode: 0, Stdout: []byte("nonsense")}, nil
	})
	_, err := Resolve(context.Background(), testDeps(files, map[string]string{"PATH": "/node/bin"}, unreadable))
	requireError(t, err, CodeNodeNotFound)
}

func TestResolveUnsupportedEnginesDeclaration(t *testing.T) {
	files := newMemFiles()
	root := pathWhistle(files, "2.10.9", "8.0.3")
	files.addFile(filepath.Join(root, "package.json"),
		`{"name":"whistle","version":"2.10.9","bin":{"w2":"bin/whistle.js"},"engines":{"node":"^20 || >=22"}}`)
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	requireError(t, err, CodeAPIIncompatible)
}

func TestResolveBrokenManagedInstallDoesNotFallBackToPath(t *testing.T) {
	files := newMemFiles()
	// 私有目录存在但元数据损坏：不能静默改用 PATH 上的另一份安装。
	files.addDir(managedRoot("/home/u", "2.10.9"))
	files.addFile(filepath.Join(managedPackageDir("/home/u", "2.10.9"), "package.json"), `{"name":"not-whistle"}`)
	pathWhistle(files, "2.10.9", "8.0.3")
	_, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil)))
	requireError(t, err, CodeExecutableNotFound)
}

func TestResolveDoesNotWriteAnything(t *testing.T) {
	files := newMemFiles()
	pathWhistle(files, "2.10.9", "8.0.3")
	before := len(files.files)
	if _, err := Resolve(context.Background(), testDeps(files,
		map[string]string{"PATH": "/p/bin:/node/bin"}, nodeRunner("v22.1.0", nil))); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(files.files) != before || len(files.removed) != 0 {
		t.Fatalf("Resolve must not write: files %d→%d removed=%v", before, len(files.files), files.removed)
	}
}
