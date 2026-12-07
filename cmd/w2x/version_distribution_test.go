//go:build !personal

package main

import (
	"context"
	"strings"
	"testing"

	"w2x/internal/buildinfo"
	"w2x/internal/cli"
)

// TestVersionDistributionPrintsOnlyVersion 固定 distribution 产物的 `--version` 输出。
//
// 验收脚本和 skill 前置检查按“只有版本号”解析它（R37），因此这里必须逐字比较：多出任何后缀
// （尤其 ` (personal)`）都说明分发产物泄漏了 flavor 信息或链接了 personal 代码。
func TestVersionDistributionPrintsOnlyVersion(t *testing.T) {
	version := buildinfo.Version
	buildinfo.Version = "9.9.9-test"
	t.Cleanup(func() { buildinfo.Version = version })

	stdout, stderr, code := runVersion(t)
	if code != 0 || stderr != "" {
		t.Fatalf("--version: code=%d stderr=%q", code, stderr)
	}
	if want := "9.9.9-test\n"; stdout != want {
		t.Fatalf("--version = %q, want %q", stdout, want)
	}
	if strings.Contains(stdout, "personal") {
		t.Fatalf("distribution --version mentions personal: %q", stdout)
	}
}

// runVersion 走真实的 cli.Run 装配执行 `--version`，返回 stdout、stderr 与退出码。
//
// 用 spec() 而不是专门的假命令：这条用例要证明的是产物层面的版本串，命令树必须与线上一致。
func runVersion(t *testing.T) (string, string, int) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := cli.Run(context.Background(), cli.Env{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"--version"}, spec())
	return stdout.String(), stderr.String(), code
}
