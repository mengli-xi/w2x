//go:build unix

package process

import (
	"errors"
	"syscall"
)

// probeExistence 用 signal 0 探测 PID 是否存在。
//
// signal 0 不投递任何信号，只走内核的存在性/权限检查：成功说明进程存在（即使它属于别的用户，
// 权限不足时返回 EPERM），ESRCH 才说明 PID 已不存在。
func probeExistence(pid int) error {
	return syscall.Kill(pid, 0)
}

// isMissingProcessError 判断探测错误是否明确表示 PID 不存在。
func isMissingProcessError(err error) bool { return errors.Is(err, syscall.ESRCH) }

// isPermissionError 判断错误是否属于权限不足。
func isPermissionError(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}
