package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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
