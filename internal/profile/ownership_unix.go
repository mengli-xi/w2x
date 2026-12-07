//go:build unix

package profile

import (
	"os"
	"syscall"
)

// ownedByCurrentUser 在删除边界证明文件属当前用户；不能从目录可写推断文件所有权。
func ownedByCurrentUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}
