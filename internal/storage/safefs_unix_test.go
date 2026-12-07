//go:build unix

package storage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestCreatePrivateFileExclusiveAppliesModeWithRestrictiveUmask 证明权限是在 fd 上收紧的。
//
// umask 会在 OpenFile 阶段把 0600 掩成更窄的权限；若实现改成 close 之后按路径 chmod，目录被替换时
// 就会改到别人的文件上。这里用严格 umask 触发这条路径，要求最终仍是恰好 0600。
func TestCreatePrivateFileExclusiveAppliesModeWithRestrictiveUmask(t *testing.T) {
	dir := t.TempDir()
	previous := syscall.Umask(0o177)
	defer syscall.Umask(previous)

	target := filepath.Join(dir, "owner.json")
	if err := CreatePrivateFileExclusive(target, []byte("content\n")); err != nil {
		t.Fatalf("create: %v", err)
	}
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode().Perm() != PrivateFileMode {
		t.Fatalf("mode = %v, want %v", info.Mode().Perm(), PrivateFileMode)
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil || string(data) != "content\n" {
		t.Fatalf("content = %q (%v)", data, readErr)
	}
}
