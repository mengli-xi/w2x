//go:build !personal

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/protocol"
)

// TestFeedbackIsUnregisteredInDistribution 证明 distribution 不是“隐藏 help”：命令树里没有
// feedback，实际调用是 usage 错误（exit 2）、stdout 为空，并且不创建 personal 数据目录。
func TestFeedbackIsUnregisteredInDistribution(t *testing.T) {
	for _, entry := range commandTree(spec()) {
		if entry == "feedback" {
			t.Fatalf("distribution command tree contains %q", entry)
		}
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	document := `{"type":"problem","summary":"summary","expected":"expected","actual":"actual"}`
	for _, args := range [][]string{
		{"feedback"},
		{"feedback", "--file", "-"},
	} {
		var stdout, stderr strings.Builder
		code := cli.Run(context.Background(), cli.Env{
			Stdin: strings.NewReader(document), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(string) (string, bool) { return "", false },
		}, args, spec())
		if code != protocol.ExitUsage {
			t.Fatalf("%v: exit = %d, want %d (stderr %q)", args, code, protocol.ExitUsage, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("%v: stdout = %q, want empty", args, stdout.String())
		}
		var envelope struct {
			OK    bool `json:"ok"`
			Error struct {
				Category string `json:"category"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stderr.String()), &envelope); err != nil {
			t.Fatalf("%v: stderr is not JSON: %q: %v", args, stderr.String(), err)
		}
		if envelope.OK || envelope.Error.Category != string(protocol.CategoryUsage) {
			t.Fatalf("%v: envelope = %+v", args, envelope)
		}
	}
	// 未注册命令在参数解析阶段就失败，不解析 HOME，也不创建任何 personal 状态。
	if _, err := os.Stat(filepath.Join(home, ".w2x")); !os.IsNotExist(err) {
		t.Fatalf("distribution feedback call created state under HOME: %v", err)
	}
}

// TestFeedbackHelpIsAbsentInDistribution 断言 distribution 根 help 不把 feedback 当成可用入口。
func TestFeedbackHelpIsAbsentInDistribution(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"--help"}, spec())
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("--help: code=%d stderr=%q", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "feedback") {
		t.Fatalf("distribution help mentions feedback:\n%s", stdout.String())
	}
}
