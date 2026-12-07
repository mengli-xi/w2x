//go:build unix

package storage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSecureStateRootOnlyTightensOwnedPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0700, 0755, 0777} {
		t.Run(mode.String(), func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, mode); err != nil {
				t.Fatal(err)
			}
			changed, err := SecureStateRoot(root)
			if err != nil || changed != (mode != 0700) {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			info, err := os.Stat(root)
			if err != nil || info.Mode().Perm() != 0700 {
				t.Fatalf("root=%v err=%v", info, err)
			}
			changed, err = SecureStateRoot(root)
			if err != nil || changed {
				t.Fatalf("repeated change=%v err=%v", changed, err)
			}
		})
	}
}

func TestSecureStateRootRejectsSymlinkAndDoesNotGrantOwnerPermissions(t *testing.T) {
	parent := t.TempDir()
	root, link := filepath.Join(parent, "root"), filepath.Join(parent, "link")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, err := SecureStateRoot(link); ReasonOf(err) != "STATE_ROOT_SYMLINK" {
		t.Fatalf("symlink: %v", err)
	}
	if info, _ := os.Stat(root); info.Mode().Perm() != 0755 {
		t.Fatal("changed symlink target")
	}
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0700) })
	if _, err := SecureStateRoot(root); ReasonOf(err) != "STATE_ROOT_OWNER_PERMISSIONS_REQUIRED" {
		t.Fatalf("owner permissions: %v", err)
	}
	if info, _ := os.Stat(root); info.Mode().Perm() != 0500 {
		t.Fatal("granted owner permissions")
	}
}

type rootInfoWithStat struct {
	os.FileInfo
	stat *syscall.Stat_t
}

func (i rootInfoWithStat) Sys() any { return i.stat }

// TestStateRootOwnerGuard 在 stat 边界注入其他 UID；沙箱不 chown，也不触碰别人的目录。
func TestStateRootOwnerGuard(t *testing.T) {
	root := t.TempDir()
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	stat := *info.Sys().(*syscall.Stat_t)
	stat.Uid = uint32(os.Geteuid()) + 1
	if err := checkStateRoot(rootInfoWithStat{info, &stat}); ReasonOf(err) != "STATE_ROOT_OWNER_MISMATCH" {
		t.Fatalf("owner: %v", err)
	}
	if current, _ := os.Stat(root); current.Mode().Perm() != info.Mode().Perm() {
		t.Fatal("owner validation changed directory")
	}
}
