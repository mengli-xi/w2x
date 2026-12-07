//go:build unix

package storage

import (
	"os"
	"syscall"
)

// FileIdentity 返回一个目录项的 (dev, ino)，用来证明两次 lstat 看到的是同一个目录项。
//
// lock-free 短读用它挡住“读取期间 Record 目录被 rename 走、同名新目录被创建”的竞态：
// 只比较路径无法发现替换，只有 dev/ino 都是同一个值才说明读到的还是同一棵子树。
// 非 unix 平台没有等价的可移植字段，见 file_identity_other.go。
func FileIdentity(info os.FileInfo) (uint64, uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(stat.Dev), uint64(stat.Ino), true
}
