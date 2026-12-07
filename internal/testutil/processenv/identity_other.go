//go:build !darwin

package processenv

import (
	"errors"
	"os"
	"runtime"
)

// IdentityError 检查 Linux 的 proc 文件；其他平台没有已实现的 birth identity。
func IdentityError() error {
	if runtime.GOOS != "linux" {
		return errors.New("unsupported process identity platform")
	}
	if _, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err != nil {
		return err
	}
	_, err := os.ReadFile("/proc/self/stat")
	return err
}
