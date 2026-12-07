//go:build !unix

package storage

import "os"

const stateRootOpenFlags = os.O_RDONLY

// checkStateRootOwner 无法证明属主的平台不收紧目录权限，也不继续访问状态。
func checkStateRootOwner(os.FileInfo) error {
	return unsafeEntry("STATE_ROOT_OWNER_UNAVAILABLE")
}
