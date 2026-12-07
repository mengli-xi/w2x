package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/protocol"
)

// 本文件覆盖生产装配把 Session 命令诊断日志接进真实命令树（ADR 0020 R36）。
//
// 它不启动 Whistle、不依赖 ps：只验证 `spec()` 真的装配了诊断钩子，并且在临时 HOME 里既不创建
// 任何诊断文件，也不改变命令的退出码。

const unknownSession = "11111111-1111-4111-8111-111111111111"

// TestSpecWiresSessionDiagnostics 断言两种 flavor 的生产装配都接上了诊断钩子。
func TestSpecWiresSessionDiagnostics(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	assembled := spec()
	if assembled.Diagnostics == nil {
		t.Fatal("production spec must wire the session diagnostics hook")
	}
	// `session new` 在 state 发布之前没有目标，装配层面就必须跳过它。
	if finish := assembled.Diagnostics.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.new", DataVersion: 2},
	}); finish != nil {
		t.Fatal("session.new must not be diagnosed")
	}
	// 不存在的目标同样不写诊断。
	if finish := assembled.Diagnostics.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.status", DataVersion: 2},
		Selector:   func() (string, bool) { return unknownSession, true },
	}); finish != nil {
		t.Fatal("unknown session must not produce a diagnostic ticket")
	}
	assertNoDiagnosticsFile(t, os.Getenv("HOME"))
}

// TestRunSessionStatusDoesNotWriteDiagnosticsWithoutTarget 走真实 CLI 入口确认失败命令不变、不落盘。
func TestRunSessionStatusDoesNotWriteDiagnosticsWithoutTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"session", "status", unknownSession}, spec())
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "SESSION_NOT_FOUND") {
		t.Fatalf("stderr = %q, want SESSION_NOT_FOUND", stderr.String())
	}
	assertNoDiagnosticsFile(t, home)
}

// assertNoDiagnosticsFile 断言临时 HOME 里没有出现诊断日志。
func assertNoDiagnosticsFile(t *testing.T, home string) {
	t.Helper()
	root := filepath.Join(home, ".w2x", "go-v1")
	found := ""
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.IsDir() {
			return nil
		}
		if strings.EqualFold(filepath.Base(path), "events.ndjson") {
			found = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if found != "" {
		t.Fatalf("unexpected diagnostics file %s", found)
	}
}
