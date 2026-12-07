package storage

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failingReader 先给出部分内容再失败，用于模拟原子写中途失败。
type failingReader struct{ sent bool }

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "partial"), nil
	}
	return 0, errors.New("simulated read failure")
}

func TestEnsureRootCreatesPrivateDirectories(t *testing.T) {
	home := t.TempDir()
	paths := mustPaths(t, home)
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	for _, dir := range []string{paths.Base(), paths.Root()} {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat %q: %v", dir, err)
		}
		if !info.IsDir() || info.Mode().Perm() != PrivateDirectoryMode {
			t.Fatalf("%q mode = %v", dir, info.Mode())
		}
	}
	// 已存在的目录再次 ensure 应幂等，并把宽权限收敛回 0700。
	if err := os.Chmod(paths.Root(), 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot second call: %v", err)
	}
	info, _ := os.Lstat(paths.Root())
	if info.Mode().Perm() != PrivateDirectoryMode {
		t.Fatalf("mode = %v after second ensure", info.Mode())
	}
}

func TestEnsureRootRejectsSymlinkedComponent(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, ".w2x")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	paths := mustPaths(t, home)
	err := paths.EnsureRoot()
	if err == nil {
		t.Fatal("EnsureRoot followed a symlinked component")
	}
	entries, readErr := os.ReadDir(outside)
	if readErr != nil {
		t.Fatalf("readdir outside: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("wrote through symlink: %v", entries)
	}
}

func TestEnsureRootRejectsNonDirectoryComponent(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".w2x"), []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := mustPaths(t, home).EnsureRoot(); err == nil {
		t.Fatal("EnsureRoot accepted a regular file as .w2x")
	}
}

func TestEnsureRootRejectsNonDirectoryHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(home, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := mustPaths(t, home).EnsureRoot(); err == nil {
		t.Fatal("EnsureRoot accepted a regular file as HOME")
	}
}

func TestEnsurePrivateChildDirectoryRejectsSymlinkChild(t *testing.T) {
	parent := t.TempDir()
	outside := t.TempDir()
	child := filepath.Join(parent, "locks")
	if err := os.Symlink(outside, child); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := EnsurePrivateChildDirectory(child); err == nil {
		t.Fatal("EnsurePrivateChildDirectory followed a symlink")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote through symlink: %v", entries)
	}
	// 父级必须是真实目录。
	if err := EnsurePrivateChildDirectory(filepath.Join(parent, "locks", "nested")); err == nil {
		t.Fatal("accepted a symlinked parent")
	}
}

func TestCreatePrivateDirectoryExclusiveReportsExisting(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "attachments.lock")
	if err := CreatePrivateDirectoryExclusive(child); err != nil {
		t.Fatalf("first create: %v", err)
	}
	err := CreatePrivateDirectoryExclusive(child)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second create err = %v, want EEXIST", err)
	}
	if err := EnsurePrivateChildDirectory(filepath.Join(parent, "locks", "nested", "..", "x")); err == nil {
		t.Fatal("accepted a non-clean path")
	}
}

func TestAtomicWritePrivateFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "session.json")
	if err := AtomicWritePrivateFile(target, []byte("first")); err != nil {
		t.Fatalf("write: %v", err)
	}
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode().Perm() != PrivateFileMode {
		t.Fatalf("mode = %v", info.Mode())
	}
	if data, _ := os.ReadFile(target); string(data) != "first" {
		t.Fatalf("content = %q", data)
	}
	// 覆盖已有 0600 文件是允许的，且不会留下临时文件。
	if err := AtomicWritePrivateFile(target, []byte("second")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "second" {
		t.Fatalf("content = %q", data)
	}
	assertNoTemporaryFiles(t, dir)
}

func TestAtomicWritePrivateFileRefusesUnsafeTarget(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := AtomicWritePrivateFile(link, []byte("x")); err == nil {
		t.Fatal("wrote through a symlink target")
	}
	if data, _ := os.ReadFile(outside); string(data) != "keep" {
		t.Fatalf("outside content = %q", data)
	}
	wide := filepath.Join(dir, "wide.json")
	if err := os.WriteFile(wide, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := AtomicWritePrivateFile(wide, []byte("x")); err == nil {
		t.Fatal("overwrote a wide-permission target")
	}
}

func TestAtomicWritePrivateFileCleansUpOnFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := atomicWritePrivateFile(target, &failingReader{}, SyncDirectory, nil); err == nil {
		t.Fatal("write unexpectedly succeeded")
	}
	if data, _ := os.ReadFile(target); string(data) != "original" {
		t.Fatalf("target was modified: %q", data)
	}
	assertNoTemporaryFiles(t, dir)
}

// TestAtomicWritePrivateFileReportsDurabilityFailure 覆盖 rename 成功后的目录 fsync 失败。
//
// rename 不可回滚，因此这里必须返回 *DurabilityError（reasonCode=DIRECTORY_SYNC_FAILED），而不是
// 普通写入失败：目标已经被替换，调用方不能把它当成“写入没有发生”。
func TestAtomicWritePrivateFileReportsDurabilityFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	syncErr := errors.New("directory fsync failed")
	err := atomicWritePrivateFile(target, bytes.NewReader([]byte("replacement")),
		func(string) error { return syncErr }, nil)
	if err == nil {
		t.Fatal("write unexpectedly succeeded")
	}
	var durabilityErr *DurabilityError
	if !errors.As(err, &durabilityErr) || durabilityErr.Reason != "DIRECTORY_SYNC_FAILED" {
		t.Fatalf("err = %T %v, want *DurabilityError", err, err)
	}
	if !errors.Is(err, syncErr) {
		t.Fatalf("DurabilityError lost the underlying cause: %v", err)
	}
	if reason := ReasonOf(err); reason != "DIRECTORY_SYNC_FAILED" {
		t.Fatalf("reason = %q", reason)
	}
	// 目标已被替换：语义必须与“完全没写”不同。
	if data, _ := os.ReadFile(target); string(data) != "replacement" {
		t.Fatalf("target content = %q, want replacement", data)
	}
	if info, statErr := os.Lstat(target); statErr != nil || info.Mode().Perm() != PrivateFileMode {
		t.Fatalf("target mode = %v, %v", info, statErr)
	}
	assertNoTemporaryFiles(t, dir)
}

func TestReadPrivateFileLimited(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "owner.json")
	if err := os.WriteFile(target, []byte("12345"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := ReadPrivateFileLimited(target, 5)
	if err != nil || string(data) != "12345" {
		t.Fatalf("read = %q, %v", data, err)
	}
	if _, err := ReadPrivateFileLimited(target, 4); err == nil {
		t.Fatal("read over the limit did not fail")
	}
	if _, err := ReadPrivateFileLimited(target, -1); err == nil {
		t.Fatal("negative limit accepted")
	}
	if _, err := ReadPrivateFileLimited(filepath.Join(dir, "missing.json"), 5); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing err = %v", err)
	}
}

func TestReadPrivateFileLimitedRejectsUnsafeEntries(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := ReadPrivateFileLimited(link, 64); !isUnsafeReason(err, "FILE_NOT_REGULAR") {
		t.Fatalf("symlink err = %v", err)
	}
	wide := filepath.Join(dir, "wide.json")
	if err := os.WriteFile(wide, []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := ReadPrivateFileLimited(wide, 64); !isUnsafeReason(err, "FILE_MODE_INVALID") {
		t.Fatalf("wide mode err = %v", err)
	}
	if _, err := ReadPrivateFileLimited(dir, 64); !isUnsafeReason(err, "FILE_NOT_REGULAR") {
		t.Fatalf("directory err = %v", err)
	}
}

func TestRemoveOwnedDirectory(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "session-abc.lock")
	nested := filepath.Join(target, "quarantine")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, "owner.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nested, "x"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := RemoveOwnedDirectory(target); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("target still exists: %v", err)
	}
}

func TestRemoveOwnedDirectoryRefusesSymlinkContent(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	parent := t.TempDir()
	target := filepath.Join(parent, "lock")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "keep"), filepath.Join(target, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := RemoveOwnedDirectory(target); !isUnsafeReason(err, "OWNED_DIRECTORY_SYMLINK") {
		t.Fatalf("err = %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(outside, "keep")); string(data) != "keep" {
		t.Fatalf("outside content = %q", data)
	}
}

func TestRemoveOwnedDirectoryRefusesOversizedSet(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "lock")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for index := 0; index <= maxOwnedDirectoryEntries; index++ {
		name := filepath.Join(target, fmt.Sprintf("entry-%03d", index))
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if err := RemoveOwnedDirectory(target); !isUnsafeReason(err, "OWNED_DIRECTORY_TOO_LARGE") {
		t.Fatalf("err = %v", err)
	}
}

func TestReasonOf(t *testing.T) {
	if got := ReasonOf(unsafeEntry("FILE_NOT_REGULAR")); got != "FILE_NOT_REGULAR" {
		t.Fatalf("reason = %q", got)
	}
	if got := ReasonOf(fs.ErrNotExist); got != "ENOENT" {
		t.Fatalf("reason = %q", got)
	}
	if got := ReasonOf(fs.ErrPermission); got != "EACCES" {
		t.Fatalf("reason = %q", got)
	}
	if got := ReasonOf(fs.ErrExist); got != "EEXIST" {
		t.Fatalf("reason = %q", got)
	}
	if got := ReasonOf(io.ErrUnexpectedEOF); got != "IO_FAILED" {
		t.Fatalf("reason = %q", got)
	}
}

// assertNoTemporaryFiles 断言目录里没有本次写入残留的临时文件。
func assertNoTemporaryFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") || strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("temporary file left behind: %q", entry.Name())
		}
	}
}

// isUnsafeReason 判断错误是否带指定安全 reason。
func isUnsafeReason(err error, reason string) bool {
	var unsafeErr *UnsafeEntryError
	return errors.As(err, &unsafeErr) && unsafeErr.Reason == reason
}

func TestCreatePrivateFileExclusive(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "owner.json")
	if err := CreatePrivateFileExclusive(target, []byte("first\n")); err != nil {
		t.Fatalf("create: %v", err)
	}
	// create-if-absent：目标已存在时必须失败且不改写内容（锁 owner 发布依赖这一保证）。
	err := CreatePrivateFileExclusive(target, []byte("second\n"))
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second create err = %v, want EEXIST", err)
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil || string(data) != "first\n" {
		t.Fatalf("target content = %q (%v)", data, readErr)
	}
	info, statErr := os.Lstat(target)
	if statErr != nil || info.Mode().Perm() != PrivateFileMode {
		t.Fatalf("mode = %v (%v)", info.Mode(), statErr)
	}
	if err := CreatePrivateFileExclusive(filepath.Join(dir, "missing", "owner.json"), []byte("x")); err == nil {
		t.Fatal("created a file under a missing parent")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("unexpected directory entries: %v", entries)
	}
}

// TestAtomicWritePrivateFileGuardedRunsFenceBeforeRename 覆盖 pointer 发布前的锁复核时机。
//
// fence 必须在 rename 之前执行：返回错误时目标保持原样、临时文件被清理；这正是 Rule HEAD/current
// pointer 不能被已丢失锁的写入方替换的保证。
func TestAtomicWritePrivateFileGuardedRunsFenceBeforeRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "head.json")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	fenceErr := errors.New("lock lost")
	calls := 0
	err := AtomicWritePrivateFileGuarded(target, []byte("replacement"), func() error {
		calls++
		if data, readErr := os.ReadFile(target); readErr != nil || string(data) != "original" {
			t.Fatalf("fence ran after rename: %q (%v)", data, readErr)
		}
		return fenceErr
	})
	if !errors.Is(err, fenceErr) {
		t.Fatalf("err = %v, want the fence error", err)
	}
	if calls != 1 {
		t.Fatalf("fence calls = %d", calls)
	}
	if data, _ := os.ReadFile(target); string(data) != "original" {
		t.Fatalf("target was replaced despite fence failure: %q", data)
	}
	assertNoTemporaryFiles(t, dir)

	if err := AtomicWritePrivateFileGuarded(target, []byte("replacement"), func() error { return nil }); err != nil {
		t.Fatalf("guarded write: %v", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "replacement" {
		t.Fatalf("target = %q", data)
	}
}
