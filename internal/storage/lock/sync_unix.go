//go:build darwin || linux

package lock

import (
	"golang.org/x/sys/unix"
	"os"
)

// syncLockFile 对锁证据使用 fsync(2)，Darwin 不请求 F_FULLFSYNC；Linux 行为不变。
// 进程崩溃的 stale 规则不变；掉电可能丢失 owner，但旧进程已退出，仍按 birth/grace/quarantine 回收。
func syncLockFile(file *os.File) error {
	if err := unix.Fsync(int(file.Fd())); err != nil {
		return &os.PathError{Op: "fsync", Path: file.Name(), Err: err}
	}
	return nil
}
