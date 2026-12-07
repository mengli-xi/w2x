//go:build unix

package storage

import (
	"os"
	"syscall"
)

const stateRootOpenFlags = os.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW

// checkStateRootOwner 只认可当前有效用户拥有的目录，不因可写而授权修改别人的权限。
func checkStateRootOwner(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return unsafeEntry("STATE_ROOT_OWNER_UNAVAILABLE")
	}
	if stat.Uid != uint32(os.Geteuid()) {
		return unsafeEntry("STATE_ROOT_OWNER_MISMATCH")
	}
	return nil
}
