//go:build unix

package install

import (
	"os/exec"
	"syscall"
)

// terminateSignal / killSignal 是取消时使用的两级信号。
const (
	terminateSignal = syscall.SIGTERM
	killSignal      = syscall.SIGKILL
)

// setProcessGroup 让子进程成为新进程组的组长。
//
// npm 会派生 node 子进程（安装脚本、pack 解压等）。如果只 kill npm 本身，子进程会被 init 收养并继续
// 写临时目录，随后的 RemoveAll 就会和它竞争。放进独立进程组后可以一次终止整棵树。
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// wasInterrupted 只识别 SIGINT；SIGTERM/SIGKILL 等非调用方取消不能伪装为 Ctrl-C。
func wasInterrupted(err *exec.ExitError) bool {
	status, ok := err.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGINT
}

// signalProcessGroup 向子进程所在进程组发信号；pid 为负表示整组。
func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	// 进程组可能已经退出，ESRCH 属于正常竞态，忽略即可（退出码由 Wait 给出）。
	_ = syscall.Kill(-cmd.Process.Pid, sig)
}
