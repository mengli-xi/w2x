package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestAtomicRewriteConfigFilePreservesMode 新入口仅保留原普通权限；旧入口仍由下方测试约束为 0600。
func TestAtomicRewriteConfigFilePreservesMode(t *testing.T) {
	for _, mode := range []os.FileMode{0644, 0600, 0444, 0744} {
		t.Run(mode.String(), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "shared.json")
			if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if err := AtomicRewriteConfigFileGuarded(path, []byte("new"), nil); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Fatalf("mode=%o want %o", info.Mode().Perm(), mode)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) != "new" {
				t.Fatalf("content=%q err=%v", raw, err)
			}
		})
	}
}

func TestAtomicRewriteConfigFileRejectsFailedFenceAndModeChange(t *testing.T) {
	for _, changeMode := range []bool{false, true} {
		t.Run(map[bool]string{false: "fence-failed", true: "mode-tightened"}[changeMode], func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "shared.json")
			if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0644); err != nil {
				t.Fatal(err)
			}
			fenceErr := errors.New("fence lost")
			err := AtomicRewriteConfigFileGuarded(path, []byte("new"), func() error {
				if changeMode {
					return os.Chmod(path, 0600)
				}
				return fenceErr
			})
			if err == nil || (!changeMode && !errors.Is(err, fenceErr)) {
				t.Fatalf("err=%v", err)
			}
			info, statErr := os.Stat(path)
			if statErr != nil {
				t.Fatal(statErr)
			}
			wantMode := os.FileMode(0644)
			if changeMode {
				wantMode = 0600
			}
			if info.Mode().Perm() != wantMode {
				t.Fatalf("mode=%o want %o", info.Mode().Perm(), wantMode)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) != "old" {
				t.Fatalf("content=%q err=%v", raw, err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Fatalf("temporary file remains: %v %v", entries, err)
			}
		})
	}
}

func TestAtomicRewriteConfigFileRejectsMissingAndUnsafeTargets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.json")
	if err := AtomicRewriteConfigFileGuarded(path, []byte("new"), nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0664); err != nil {
		t.Fatal(err)
	}
	if err := AtomicRewriteConfigFileGuarded(path, []byte("new"), nil); err == nil {
		t.Fatal("overwrote unsafe file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := AtomicRewriteConfigFileGuarded(path, []byte("new"), nil); err == nil {
		t.Fatal("replaced symlink")
	}
	if raw, err := os.ReadFile(target); err != nil || string(raw) != "old" {
		t.Fatalf("symlink target changed: %q %v", raw, err)
	}
}

func TestConfigFilesAcceptCheckoutButPrivateStateStaysStrict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0644, 0444, 0600} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if b, err := ReadConfigFileLimited(path, 3); err != nil || string(b) != "old" {
			t.Fatalf("config %o: %q %v", mode, b, err)
		}
		if mode != 0600 {
			if _, err := ReadPrivateFileLimited(path, 3); err == nil {
				t.Fatal("weakened private state policy")
			}
		}
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	fenceErr := errors.New("fence lost")
	if err := AtomicWriteConfigFileGuarded(path, []byte("new"), func() error { return fenceErr }); !errors.Is(err, fenceErr) {
		t.Fatalf("fence: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatal("failed publication changed old permissions")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "old" {
		t.Fatal("failed publication changed content")
	}
	if err := AtomicWriteConfigFileGuarded(path, []byte("new"), nil); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("published config is not 0600")
	}
	for _, mode := range []os.FileMode{0664, 0620, 0602, 0666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadConfigFileLimited(path, 3); err == nil {
			t.Fatalf("accepted writable-by-others %o", mode)
		}
		if err := AtomicWriteConfigFileGuarded(path, []byte("bad"), nil); err == nil {
			t.Fatalf("overwrote unsafe file %o", mode)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("target"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfigFileLimited(path, 100); err == nil {
		t.Fatal("followed symlink")
	}
	if err := AtomicWriteConfigFileGuarded(path, []byte("bad"), nil); err == nil {
		t.Fatal("replaced symlink")
	}
}
