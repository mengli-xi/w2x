//go:build unix

package storage

import "syscall"

// openNoFollow 让 reader 在内核层面拒绝符号链接，避免 lstat 之后的替换窗口被跟随。
const openNoFollow = syscall.O_NOFOLLOW

// errnoNames 把常见 errno 映射成稳定的 reasonCode，便于错误 details 诊断。
var errnoNames = map[string]syscall.Errno{
	"EIO":          syscall.EIO,
	"ENOTDIR":      syscall.ENOTDIR,
	"EISDIR":       syscall.EISDIR,
	"ELOOP":        syscall.ELOOP,
	"ENOTEMPTY":    syscall.ENOTEMPTY,
	"EMFILE":       syscall.EMFILE,
	"ENOSPC":       syscall.ENOSPC,
	"EROFS":        syscall.EROFS,
	"ENAMETOOLONG": syscall.ENAMETOOLONG,
}
