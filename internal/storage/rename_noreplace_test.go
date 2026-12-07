//go:build darwin || linux

package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// TestRenameNoReplaceConflict 保持稳定 reason，同时把内核 EEXIST 交给 errors.Is。
func TestRenameNoReplaceConflict(t *testing.T) {
	for _, kind := range []string{"file", "directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
			if err := os.WriteFile(source, []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch kind {
			case "file":
				err = os.WriteFile(target, []byte("old"), 0600)
			case "directory":
				err = os.Mkdir(target, 0700)
			case "symlink":
				err = os.Symlink("missing", target)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(target)
			if err != nil {
				t.Fatal(err)
			}
			err = RenameNoReplace(source, target)
			if !errors.Is(err, fs.ErrExist) || ReasonOf(err) != "RENAME_TARGET_EXISTS" {
				t.Fatalf("conflict = %v (%s)", err, ReasonOf(err))
			}
			after, err := os.Lstat(target)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("target replaced: %v", err)
			}
			if data, err := os.ReadFile(source); err != nil || string(data) != "new" {
				t.Fatalf("source = %q, %v", data, err)
			}
		})
	}
}

// TestRenameNoReplaceConcurrentPublish 直接竞争同一个 canonical，只有一个内核发布点能成功。
func TestRenameNoReplaceConcurrentPublish(t *testing.T) {
	dir := t.TempDir()
	const writers = 64
	sources := make([]string, writers)
	for i := range sources {
		sources[i] = filepath.Join(dir, strconv.Itoa(i))
		if err := os.WriteFile(sources[i], []byte(sources[i]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	gate := make(chan struct{})
	results := make(chan error, writers)
	var wg sync.WaitGroup
	for _, source := range sources {
		wg.Add(1)
		go func() { defer wg.Done(); <-gate; results <- RenameNoReplace(source, filepath.Join(dir, "canonical")) }()
	}
	close(gate)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, fs.ErrExist) {
			t.Errorf("loser = %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful publishers = %d, want 1", successes)
	}
}
