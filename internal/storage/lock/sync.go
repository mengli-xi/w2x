package lock

import (
	"os"
	"path/filepath"

	"w2x/internal/storage"
)

// writePendingOwner 只为锁 owner 选择普通 fsync，不把弱同步用于持久状态。
func writePendingOwner(target string, data []byte) error {
	return storage.AtomicWriteLockOwner(target, data, syncLockFile, syncLockDirectory)
}

// syncLockDirectory 用与 owner 相同的普通 fsync 确认锁目录项变更。
func syncLockDirectory(directory string) error {
	file, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return syncLockFile(file)
}

// removeLockDirectory 保留 owned 删除的类型/容量限制，再用锁专用屏障确认清理。
func removeLockDirectory(target string) error {
	if err := storage.RemoveOwnedDirectoryDeferredSync(target); err != nil {
		return err
	}
	return syncLockDirectory(filepath.Dir(target))
}
