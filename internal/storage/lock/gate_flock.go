//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package lock

import (
	"errors"
	"os"
	"syscall"
)

// gateFileLockSupported 表示本平台提供 flock，锁定争用可以真正排队。
const gateFileLockSupported = true

// gateFileOpenFlags 打开/创建闸门文件：独占 flock 需要可写 fd，O_NOFOLLOW 拒绝符号链接替换。
const gateFileOpenFlags = os.O_CREATE | os.O_RDWR | syscall.O_NOFOLLOW

// tryLockGate 以非阻塞方式独占 flock。
//
// 返回 errGateBusy 表示别的进程仍持有闸门；其他错误（EBADF、ENOLCK 等）原样返回，由调用方折算成
// SESSION_STATE_IO_FAILED，不能把“锁不住”当成“拿到闸门”。
func tryLockGate(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errGateBusy
	}
	return err
}

// unlockGate 释放 flock；fd 关闭时内核也会释放，这里显式调用只是让下一次尝试更早看到空闲。
func unlockGate(file *os.File) {
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}
