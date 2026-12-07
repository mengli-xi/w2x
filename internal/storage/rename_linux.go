package storage

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameNoReplace 依赖文件系统的 RENAME_NOREPLACE 支持，旧内核/文件系统不降级。
func renameNoReplace(source, target string) error {
	err := unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		return errors.Join(unsafeEntry("ATOMIC_NOREPLACE_UNSUPPORTED"), err)
	}
	return err
}
