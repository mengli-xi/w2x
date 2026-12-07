package storage

import (
	"bytes"
	"os"
)

// AtomicWriteLockOwner 仅供锁的 pending owner 发布使用，显式传入锁专用同步。
//
// 安全检查、原子替换与 DurabilityError 和普通 writer 共用；普通状态文件不能使用这个入口。
func AtomicWriteLockOwner(target string, data []byte, syncFile func(*os.File) error, syncDir func(string) error) error {
	return atomicWriteFileSynced(target, bytes.NewReader(data), PrivateFileMode, syncFile, syncDir, nil, assertReplaceableTarget, os.Rename)
}

// CreateLockOwnerExclusive 仅供 canonical owner 使用，保留 O_EXCL、fd chmod 和 inode 清理保护。
// 同步由锁包显式选择，不改变 CreatePrivateFileExclusive 的持久化强度。
func CreateLockOwnerExclusive(target string, data []byte, syncFile func(*os.File) error, syncDir func(string) error) error {
	return createPrivateFileExclusive(target, data, syncFile, syncDir)
}
