package storage

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestAtomicCreatePrivateFileBeforePublish 在文件 fsync 后、rename 前模拟崩溃：canonical 不得已经可见。
func TestAtomicCreatePrivateFileBeforePublish(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "attachment.json")
	stopped := errors.New("publication interrupted")
	err := AtomicCreatePrivateFileGuarded(target, []byte("complete journal"), func() error {
		if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("canonical visible before commit: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("temporary entries = %d", len(entries))
		}
		temporary := filepath.Join(dir, entries[0].Name())
		data, err := ReadPrivateFileLimited(temporary, 100)
		if err != nil || string(data) != "complete journal" {
			t.Fatalf("staged = %q, %v", data, err)
		}
		return stopped
	})
	if !errors.Is(err, stopped) {
		t.Fatalf("fence error = %v", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("interrupted canonical = %v", err)
	}
	assertNoTemporaryFiles(t, dir)
}

func TestAtomicCreatePrivateFileKeepsPublishedOnSyncFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "attachment.json")
	syncErr := errors.New("directory sync failed")
	syncs := 0
	err := atomicCreatePrivateFile(target, bytes.NewBufferString("complete"), func(directory string) error {
		syncs++
		if directory != dir {
			t.Errorf("sync directory = %q", directory)
		}
		data, err := os.ReadFile(target)
		if err != nil || string(data) != "complete" {
			t.Fatalf("canonical at barrier = %q, %v", data, err)
		}
		return syncErr
	}, nil)
	var durability *DurabilityError
	if !errors.As(err, &durability) || !errors.Is(err, syncErr) || syncs != 1 {
		t.Fatalf("err = %v, syncs = %d", err, syncs)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "complete" {
		t.Fatalf("canonical removed: %q, %v", data, err)
	}
	assertNoTemporaryFiles(t, dir)
}

func TestAtomicCreatePrivateFileRefusesExistingAndPartialWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "attachment.json")
	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := AtomicCreatePrivateFileGuarded(target, []byte("new"), nil); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("conflict = %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "old" {
		t.Fatalf("existing = %q, %v", data, err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := atomicCreatePrivateFile(target, &failingReader{}, SyncDirectory, nil); err == nil {
		t.Fatal("partial write succeeded")
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("partial canonical = %v", err)
	}
	assertNoTemporaryFiles(t, dir)
}
