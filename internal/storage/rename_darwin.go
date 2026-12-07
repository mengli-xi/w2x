package storage

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameNoReplace 不用普通 rename 模拟排他发布；EINVAL 也可能表示卷不支持该标志。
func renameNoReplace(source, target string) error {
	err := unix.RenamexNp(source, target, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		return errors.Join(unsafeEntry("ATOMIC_NOREPLACE_UNSUPPORTED"), err)
	}
	return err
}
