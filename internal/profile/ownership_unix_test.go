//go:build unix

package profile

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type ownershipInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i ownershipInfo) Sys() any { return &i.stat }
func TestRemovalOwnershipProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	write(t, path, []byte("{}"))
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !ownedByCurrentUser(info) {
		t.Fatal("current user's file rejected")
	}
	stat := *info.Sys().(*syscall.Stat_t)
	stat.Uid = uint32(os.Geteuid()) + 1
	if ownedByCurrentUser(ownershipInfo{info, stat}) {
		t.Fatal("different owner accepted")
	}
}
