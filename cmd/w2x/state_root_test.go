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
)

// TestFreshSetupCreatesPrivateRoot 通过真实 setup 入口验证首次目录创建权限；假的 npm 只拒绝下载。
func TestFreshSetupCreatesPrivateRoot(t *testing.T) {
	home := t.TempDir()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	t.Setenv("WHISTLE_PATH", filepath.Join(home, "whistle-data"))
	t.Setenv("W2X_SESSION", "")
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{Stdout: &stdout, Stderr: &stderr, LookupEnv: os.LookupEnv}, []string{"setup"}, spec())
	if code != 1 || !strings.Contains(stderr.String(), "WHISTLE_INSTALL_FAILED") {
		t.Fatalf("setup: %d %s", code, &stderr)
	}
	if info, err := os.Stat(filepath.Join(home, ".w2x")); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("fresh root=%v err=%v", info, err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".w2x", "go-v1")); !os.IsNotExist(err) {
		t.Fatalf("fresh setup created old root: %v", err)
	}
}

// TestWideStateRootList 验证真实只读入口先收紧权限，保留 profiles 且不另写诊断。
func TestWideStateRootList(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("W2X_SESSION", "")
	root := filepath.Join(home, ".w2x")
	profiles := filepath.Join(root, "profiles")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{Stdout: &stdout, Stderr: &stderr, LookupEnv: os.LookupEnv}, []string{"session", "list"}, spec())
	if code != 0 {
		t.Fatalf("list: %d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if info, err := os.Stat(root); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("root=%v err=%v", info, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "profiles" {
		t.Fatalf("unexpected state writes: %v %v", entries, err)
	}
}

// TestStateRootDispatchBoundary 验证安全准入早于业务/诊断；帮助、参数错误和离线 skill 不访问根。
func TestStateRootDispatchBoundary(t *testing.T) {
	for _, kind := range []string{"symlink", "file"} {
		t.Run(kind, func(t *testing.T) {
			home, target := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("W2X_SESSION", "")
			root := filepath.Join(home, ".w2x")
			reason := "STATE_ROOT_NOT_DIRECTORY"
			if kind == "symlink" {
				reason = "STATE_ROOT_SYMLINK"
				if err := os.Symlink(target, root); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(root, []byte("untouched"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"setup"}, {"session", "list"}, {"profile", "list"}} {
				var stdout, stderr bytes.Buffer
				code := cli.Run(context.Background(), cli.Env{Stdout: &stdout, Stderr: &stderr, LookupEnv: os.LookupEnv}, args, spec())
				if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "STATE_ROOT_UNSAFE") || !strings.Contains(stderr.String(), reason) {
					t.Fatalf("%v: %d stdout=%s stderr=%s", args, code, &stdout, &stderr)
				}
			}
			for _, args := range [][]string{{"--version"}, {"--help"}, {"setup", "--help"}, {"session", "list", "--unknown"}, {"skills", "get", "--format", "text"}} {
				var stdout, stderr bytes.Buffer
				code := cli.Run(context.Background(), cli.Env{Stdout: &stdout, Stderr: &stderr, LookupEnv: os.LookupEnv}, args, spec())
				want := 0
				if strings.Contains(strings.Join(args, " "), "--unknown") {
					want = 2
				}
				if code != want || strings.Contains(stderr.String(), "STATE_ROOT_UNSAFE") {
					t.Fatalf("%v: %d %s", args, code, &stderr)
				}
			}
			entries, err := os.ReadDir(target)
			if err != nil || len(entries) != 0 {
				t.Fatalf("wrote through symlink: %v %v", entries, err)
			}
			if kind == "file" {
				data, err := os.ReadFile(root)
				if err != nil || string(data) != "untouched" {
					t.Fatalf("changed rejected file: %q %v", data, err)
				}
			}
		})
	}
}

// TestStateListIgnoresOldLayout 固定无旧布局支持：旧名称索引不参与查询，也不被移动或提示。
func TestStateListIgnoresOldLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("W2X_SESSION", "")
	old := filepath.Join(home, ".w2x", "go-v1", "names")
	if err := os.MkdirAll(old, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(old, "old.json")
	if err := os.WriteFile(file, []byte("not read"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{Stdout: &stdout, Stderr: &stderr, LookupEnv: os.LookupEnv}, []string{"session", "list"}, spec())
	var envelope struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || code != 0 || len(envelope.Data) != 0 || stderr.Len() != 0 {
		t.Fatalf("list: %d stdout=%s stderr=%s err=%v", code, &stdout, &stderr, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "not read" {
		t.Fatalf("old entry changed: %q %v", data, err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".w2x"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "go-v1" {
		t.Fatalf("unexpected state writes: %v %v", entries, err)
	}
}
