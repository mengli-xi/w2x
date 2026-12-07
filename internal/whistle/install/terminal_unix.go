//go:build darwin || linux

package install

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// IsTerminal 通过平台 termios ioctl 识别真实终端，不把 /dev/null 等字符设备当作终端。
// 无效或已关闭的文件描述符返回 false，不改变终端状态。
func IsTerminal(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), getTermios)
	return err == nil
}

// prepareTerminal 保留独立进程组的取消保护，同时将控制终端交给交互子进程。
// 返回的收尾必须在 Wait 后执行：恢复前台组与原 termios，避免中断留下 raw mode。
func prepareTerminal(cmd *exec.Cmd, terminal *os.File) (func() error, error) {
	if terminal == nil {
		return func() error { return nil }, nil
	}
	fd := int(terminal.Fd())
	group, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil {
		return nil, err
	}
	state, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return nil, err
	}
	cmd.SysProcAttr.Foreground = true
	cmd.SysProcAttr.Ctty = fd
	return func() error {
		// 此时父进程暂在后台，必须忽略（不能仅捕获）SIGTTOU：孤立后台组的终端 ioctl
		// 在信号未被忽略/阻塞时会返回 EIO。只覆盖恢复窗口，并保留继承的 ignored 状态。
		if !signal.Ignored(syscall.SIGTTOU) {
			// w2x 不订阅 SIGTTOU；先 Notify 让 runtime 保存原始 disposition，再临时 Ignore。
			// Reset 恢复系统 disposition，但不会清除 Go 的 ignored 记账，需再 Notify/Stop 一次。
			notifications := make(chan os.Signal, 1)
			signal.Notify(notifications, syscall.SIGTTOU)
			signal.Ignore(syscall.SIGTTOU)
			defer func() {
				signal.Reset(syscall.SIGTTOU)
				signal.Notify(notifications, syscall.SIGTTOU)
				signal.Stop(notifications)
			}()
		}
		return errors.Join(unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, group), unix.IoctlSetTermios(fd, setTermios, state))
	}, nil
}
