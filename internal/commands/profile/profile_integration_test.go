//go:build integration

package profile_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	profilecmd "w2x/internal/commands/profile"
	rulescmd "w2x/internal/commands/rules"
	valuescmd "w2x/internal/commands/values"
	sessiondiag "w2x/internal/diagnostics"
	"w2x/internal/profile"
	"w2x/internal/profile/discovery"
	"w2x/internal/testutil/processenv"
)

// TestIntegrationProfileProcessHelper 只在父测试启动的子进程中执行生产 CLI 装配。
func TestIntegrationProfileProcessHelper(t *testing.T) {
	if os.Getenv("W2X_PROFILE_TEST_CHILD") != "1" {
		return
	}
	index := 0
	for i, a := range os.Args {
		if a == "--" {
			index = i + 1
			break
		}
	}
	if index == 0 {
		os.Exit(2)
	}
	modules := append(profilecmd.Modules(profilecmd.DefaultDeps()), rulescmd.Modules(rulescmd.DefaultDeps())...)
	modules = append(modules, valuescmd.Modules(valuescmd.DefaultDeps())...)
	exit := cli.Run(context.Background(), cli.Env{Stdin: strings.NewReader(""), Stdout: os.Stdout, Stderr: os.Stderr, LookupEnv: os.LookupEnv}, os.Args[index:], cli.Spec{Modules: modules, Diagnostics: sessiondiag.Default()})
	os.Exit(exit)
}

// TestIntegrationProfileProcessQueue 验证真实跨进程身份、排队、原子读改写及完全无 Session 的生产路径。
// 平台身份数据不可读时在任何子进程/文件写入前 skip，不能用 fake identity 绕过集成门槛。
func TestIntegrationProfileProcessQueue(t *testing.T) {
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform identity unavailable; run profile process queue on host: %v", err)
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	workspace := filepath.Join(root, "workspace")
	whistle := filepath.Join(root, "whistle")
	for _, dir := range []string{home, workspace, whistle} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command(executable, append([]string{"-test.run=^TestIntegrationProfileProcessHelper$", "--"}, args...)...)
		cmd.Dir = workspace
		for _, e := range os.Environ() {
			key, _, _ := strings.Cut(e, "=")
			if key != "HOME" && key != "WHISTLE_PATH" && key != "W2X_SESSION" && key != "W2X_FORMAT" && key != "W2X_PROFILE_TEST_CHILD" {
				cmd.Env = append(cmd.Env, e)
			}
		}
		cmd.Env = append(cmd.Env, "HOME="+home, "WHISTLE_PATH="+whistle, "W2X_SESSION=not-a-session", "W2X_PROFILE_TEST_CHILD=1")
		return cmd
	}
	if b, err := command("profile", "create", "project/default").CombinedOutput(); err != nil {
		t.Fatalf("create: %s %v", b, err)
	}
	const n = 6
	commands := make([]*exec.Cmd, n)
	outputs := make([]bytes.Buffer, n)
	for i := 0; i < n; i++ {
		commands[i] = command("rules", "add", fmt.Sprintf("r%d", i), "* statusCode://418", "--profile", "project/default")
		commands[i].Stdout = &outputs[i]
		commands[i].Stderr = &outputs[i]
		if err := commands[i].Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if commands[i].ProcessState == nil {
				_ = commands[i].Wait()
			}
		})
	}
	for i, c := range commands {
		if err := c.Wait(); err != nil {
			t.Fatalf("writer %d: %s %v", i, outputs[i].String(), err)
		}
	}
	store, err := profile.New(context.Background(), home, workspace)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Read(discovery.Ref{Level: "project", Name: "default"})
	if err != nil || len(snapshot.Content.Rules) != n {
		t.Fatalf("lost update: %+v %v", snapshot.Content, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x", "go-v1", "sessions")); !os.IsNotExist(err) {
		t.Fatalf("Session state unexpectedly touched: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(workspace, ".w2x"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "profiles" {
		t.Fatalf("project lock pollution: %v %v", entries, err)
	}
	entries, err = os.ReadDir(whistle)
	if err != nil || len(entries) != 0 {
		t.Fatalf("Whistle state unexpectedly touched: %v %v", entries, err)
	}
}
