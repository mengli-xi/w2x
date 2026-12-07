//go:build personal

package main

import (
	"context"
	"strings"
	"testing"

	"w2x/internal/buildinfo"
	"w2x/internal/cli"
)

// TestVersionPersonalMarksFlavor 固定 personal 产物的 `--version` 输出。
//
// personal 打印 `<version> (personal)`（R37）：后缀只加在版本号后面，版本号字段本身的格式不变；
// skill 与支持工作用这个后缀确认手上的产物是个人版。
func TestVersionPersonalMarksFlavor(t *testing.T) {
	version := buildinfo.Version
	buildinfo.Version = "9.9.9-test"
	t.Cleanup(func() { buildinfo.Version = version })

	var stdout, stderr strings.Builder
	code := cli.Run(context.Background(), cli.Env{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"--version"}, spec())
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("--version: code=%d stderr=%q", code, stderr.String())
	}
	if want := "9.9.9-test (personal)\n"; stdout.String() != want {
		t.Fatalf("--version = %q, want %q", stdout.String(), want)
	}
}
