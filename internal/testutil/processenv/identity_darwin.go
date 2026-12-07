//go:build darwin

// Package processenv 只供测试独立检查平台取证能力，不调用生产身份解析，避免把代码缺陷当环境 skip。
package processenv

import (
	"os"

	"golang.org/x/sys/unix"
)

// IdentityError 检查当前进程的 sysctl 数据是否可读；nil 不代表生产 token 解析正确。
func IdentityError() error {
	if _, err := unix.Sysctl("kern.bootsessionuuid"); err != nil {
		return err
	}
	_, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid())
	return err
}
