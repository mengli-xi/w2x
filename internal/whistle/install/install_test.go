package install

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// npmRunner 用内存文件系统模拟 npm ci：在 cmd.Dir 里落一份 whistle 安装。
//
// 它断言调用参数与工作目录，因此单元测试既不联网、也不真的跑 npm；生产参数一旦被改动，测试会先失败。
func npmRunner(files *memFiles, version, starting string) runnerFunc {
	return func(_ context.Context, cmd Command) (Result, error) {
		if filepath.Base(cmd.Path) != "npm" {
			return Result{}, errors.New("unexpected executable: " + cmd.Path)
		}
		if strings.Join(cmd.Args, " ") != strings.Join(npmCIArgs, " ") {
			return Result{}, errors.New("unexpected npm args: " + strings.Join(cmd.Args, " "))
		}
		if !slices.Contains(cmd.Args, "--ignore-scripts") {
			return Result{}, errors.New("npm ci must run with --ignore-scripts")
		}
		files.addWhistle(filepath.Join(cmd.Dir, "node_modules", "whistle"), version, starting)
		return Result{ExitCode: 0}, nil
	}
}

// installDeps 准备只含 npm 的 PATH，安装阶段不涉及 node。
func installDeps(files *memFiles, runner Runner) Deps {
	files.addExecutable("/npm/bin/npm")
	return testDeps(files, map[string]string{"PATH": "/npm/bin"}, runner)
}

func TestInstallNoopWhenAlreadyInstalled(t *testing.T) {
	files := newMemFiles()
	target := managedRoot("/home/u", "2.10.9")
	files.addWhistle(filepath.Join(target, "node_modules", "whistle"), "2.10.9", "8.0.3")
	unexpected := runnerFunc(func(context.Context, Command) (Result, error) {
		return Result{}, errors.New("npm must not run when the installation is valid")
	})
	outcome, err := Install(context.Background(), installDeps(files, unexpected))
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if outcome.Changed || outcome.Version != "2.10.9" || outcome.Path != target {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestInstallExistingInvalidFails(t *testing.T) {
	files := newMemFiles()
	target := managedRoot("/home/u", "2.10.9")
	files.addFile(filepath.Join(target, "node_modules", "whistle", "package.json"), `{"name":"not-whistle"}`)
	unexpected := runnerFunc(func(context.Context, Command) (Result, error) {
		return Result{}, errors.New("npm must not run when the target directory is broken")
	})
	_, err := Install(context.Background(), installDeps(files, unexpected))
	pe := requireError(t, err, CodeInstallFailed)
	if pe.Details["stage"] != "verify" || pe.Details["reason"] != CodeExecutableNotFound {
		t.Fatalf("details = %+v", pe.Details)
	}
}

func TestInstallFreshRun(t *testing.T) {
	files := newMemFiles()
	outcome, err := Install(context.Background(), installDeps(files, npmRunner(files, "2.10.9", "8.0.3")))
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	target := managedRoot("/home/u", "2.10.9")
	if !outcome.Changed || outcome.Version != "2.10.9" || outcome.Path != target {
		t.Fatalf("outcome = %+v", outcome)
	}
	if !files.IsDir(target) {
		t.Fatal("target directory was not published")
	}
	// 内嵌 npm 工程必须原样写进目标目录，供以后重建时核对。
	packageJSON, err := files.ReadFile(filepath.Join(target, "package.json"))
	if err != nil || string(packageJSON) != string(runtimePackageJSON) {
		t.Fatalf("package.json = %q err=%v", packageJSON, err)
	}
	lock, err := files.ReadFile(filepath.Join(target, "package-lock.json"))
	if err != nil || string(lock) != string(runtimePackageLock) {
		t.Fatalf("lock length = %d err=%v", len(lock), err)
	}
	if leftovers := files.leftoverTemps(filepath.Dir(target), ".whistle-"); len(leftovers) != 0 {
		t.Fatalf("temp left behind: %v", leftovers)
	}
}

func TestInstallNpmFailureCleansTemp(t *testing.T) {
	files := newMemFiles()
	failing := runnerFunc(func(context.Context, Command) (Result, error) {
		return Result{ExitCode: 7}, nil
	})
	_, err := Install(context.Background(), installDeps(files, failing))
	pe := requireError(t, err, CodeInstallFailed)
	if pe.Details["stage"] != "npm-ci" || pe.Details["exitCode"] != 7 {
		t.Fatalf("details = %+v", pe.Details)
	}
	target := managedRoot("/home/u", "2.10.9")
	if files.IsDir(target) {
		t.Fatal("failed install must not publish the target directory")
	}
	if leftovers := files.leftoverTemps(filepath.Dir(target), ".whistle-"); len(leftovers) != 0 {
		t.Fatalf("temp left behind: %v", leftovers)
	}
}

func TestInstallNpmNotFound(t *testing.T) {
	files := newMemFiles()
	unexpected := runnerFunc(func(context.Context, Command) (Result, error) {
		return Result{}, errors.New("npm is missing")
	})
	deps := testDeps(files, map[string]string{"PATH": "/bin"}, unexpected)
	_, err := Install(context.Background(), deps)
	pe := requireError(t, err, CodeInstallFailed)
	if pe.Details["stage"] != "npm-not-found" {
		t.Fatalf("details = %+v", pe.Details)
	}
}

func TestInstallCancelledCleansTemp(t *testing.T) {
	files := newMemFiles()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	blocking := runnerFunc(func(runCtx context.Context, _ Command) (Result, error) {
		close(started)
		// 真实 Runner 的契约是“终止子进程并等它退出后才返回 ctx.Err()”；这里直接模拟该结果。
		<-runCtx.Done()
		return Result{}, runCtx.Err()
	})
	type result struct {
		outcome InstallOutcome
		err     error
	}
	done := make(chan result, 1)
	go func() {
		outcome, err := Install(ctx, installDeps(files, blocking))
		done <- result{outcome, err}
	}()
	<-started
	cancel()
	got := <-done
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", got.err)
	}
	target := managedRoot("/home/u", "2.10.9")
	if files.IsDir(target) {
		t.Fatal("cancelled install must not publish the target directory")
	}
	if leftovers := files.leftoverTemps(filepath.Dir(target), ".whistle-"); len(leftovers) != 0 {
		t.Fatalf("temp left behind: %v", leftovers)
	}
}

func TestInstallConcurrentRenameConflict(t *testing.T) {
	files := newMemFiles()
	target := managedRoot("/home/u", "2.10.9")
	// 模拟另一个 setup 在本次 rename 之前成功发布：目标突然出现且内容有效。
	files.beforeRename = func(_, to string) {
		if to == target && !files.IsDir(target) {
			files.addWhistle(filepath.Join(target, "node_modules", "whistle"), "2.10.9", "8.0.3")
		}
	}
	outcome, err := Install(context.Background(), installDeps(files, npmRunner(files, "2.10.9", "8.0.3")))
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if outcome.Changed || outcome.Path != target {
		t.Fatalf("outcome = %+v (loser of the race must report changed=false)", outcome)
	}
	if leftovers := files.leftoverTemps(filepath.Dir(target), ".whistle-"); len(leftovers) != 0 {
		t.Fatalf("temp left behind: %v", leftovers)
	}
}

func TestInstallVerificationRejectsWrongVersion(t *testing.T) {
	files := newMemFiles()
	_, err := Install(context.Background(), installDeps(files, npmRunner(files, "2.10.5", "8.0.3")))
	pe := requireError(t, err, CodeInstallFailed)
	if pe.Details["stage"] != "verify" || pe.Details["reason"] != CodeVersionUnsupported {
		t.Fatalf("details = %+v", pe.Details)
	}
	target := managedRoot("/home/u", "2.10.9")
	if files.IsDir(target) {
		t.Fatal("unverified install must not be published")
	}
	if leftovers := files.leftoverTemps(filepath.Dir(target), ".whistle-"); len(leftovers) != 0 {
		t.Fatalf("temp left behind: %v", leftovers)
	}
}

func TestInstallVerificationRejectsWrongStarting(t *testing.T) {
	files := newMemFiles()
	_, err := Install(context.Background(), installDeps(files, npmRunner(files, "2.10.9", "8.0.7")))
	pe := requireError(t, err, CodeInstallFailed)
	if pe.Details["stage"] != "verify" || pe.Details["reason"] != CodeAPIIncompatible {
		t.Fatalf("details = %+v", pe.Details)
	}
}

func TestInstallWriteFailureCleansTemp(t *testing.T) {
	files := newMemFiles()
	files.writeErr = errors.New("disk full")
	_, err := Install(context.Background(), installDeps(files, npmRunner(files, "2.10.9", "8.0.3")))
	pe := requireError(t, err, CodeInstallFailed)
	if pe.Details["stage"] != "prepare" {
		t.Fatalf("details = %+v", pe.Details)
	}
	target := managedRoot("/home/u", "2.10.9")
	if leftovers := files.leftoverTemps(filepath.Dir(target), ".whistle-"); len(leftovers) != 0 {
		t.Fatalf("temp left behind: %v", leftovers)
	}
}

func TestInstallRenameFailureCleansTemp(t *testing.T) {
	files := newMemFiles()
	files.renameErr = errors.New("cross-device link")
	_, err := Install(context.Background(), installDeps(files, npmRunner(files, "2.10.9", "8.0.3")))
	pe := requireError(t, err, CodeInstallFailed)
	if pe.Details["stage"] != "rename" {
		t.Fatalf("details = %+v", pe.Details)
	}
	target := managedRoot("/home/u", "2.10.9")
	if leftovers := files.leftoverTemps(filepath.Dir(target), ".whistle-"); len(leftovers) != 0 {
		t.Fatalf("temp left behind: %v", leftovers)
	}
}

func TestInstallUsesEmbeddedLockfile(t *testing.T) {
	// 内嵌锁文件把依赖钉死在公共 registry，且 starting 固定为矩阵声明的版本。
	lock := string(runtimePackageLock)
	if !strings.Contains(lock, `"whistle": "2.10.9"`) {
		t.Fatal("lockfile must pin whistle 2.10.9")
	}
	var document struct {
		Packages map[string]struct {
			Resolved string `json:"resolved"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(runtimePackageLock, &document); err != nil {
		t.Fatalf("decode embedded lockfile: %v", err)
	}
	resolvedCount := 0
	for name, entry := range document.Packages {
		if name == "" {
			continue
		} // 根工程不是下载依赖；每个实际依赖都必须有可验证的公开地址。
		parsed, err := url.Parse(entry.Resolved)
		if err != nil || parsed.Scheme != "https" || parsed.Host != "registry.npmjs.org" || parsed.User != nil {
			t.Fatalf("dependency %q must resolve through the public registry: %q", name, entry.Resolved)
		}
		resolvedCount++
	}
	if resolvedCount == 0 {
		t.Fatal("embedded lockfile has no resolved dependencies")
	}
	if !strings.Contains(lock, `"version": "8.0.3"`) {
		t.Fatal("lockfile must pin starting 8.0.3")
	}
	if strings.Contains(string(runtimePackageJSON), "registry") {
		t.Fatal("package.json must not override the registry")
	}
}
