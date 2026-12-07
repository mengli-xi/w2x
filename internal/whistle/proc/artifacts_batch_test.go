package proc

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRemoveOwnedFiles 保留逐项结果与类型保护，正常文件不因同批坏条目而被误报为失败。
func TestRemoveOwnedFiles(t *testing.T) {
	dir := t.TempDir()
	regular, absent, unsafe := filepath.Join(dir, "regular"), filepath.Join(dir, "absent"), filepath.Join(dir, "directory")
	if err := os.WriteFile(regular, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(unsafe, 0o700); err != nil {
		t.Fatal(err)
	}
	got := RemoveOwnedFiles(regular, absent, unsafe)
	for i, want := range []RemovalStatus{RemovalRemoved, RemovalAbsent, RemovalUnsafe} {
		if got[i].Status != want {
			t.Fatalf("result[%d]=%+v, want %s", i, got[i], want)
		}
	}
	if _, err := os.Stat(unsafe); err != nil {
		t.Fatalf("unsafe directory changed: %v", err)
	}
	if _, err := os.Stat(regular); !os.IsNotExist(err) {
		t.Fatalf("regular survived: %v", err)
	}
	for _, result := range RemoveOwnedFiles(regular, absent) {
		if result.Status != RemovalAbsent {
			t.Fatalf("retry=%+v", result)
		}
	}
}
