//go:build !unix

package install

import (
	"os"
	"os/exec"
)

// terminateSignal / killSignal 在非 Unix 平台退化为同一个终止动作。
const (
	terminateSignal = os.Kill
	killSignal      = os.Kill
)

// setProcessGroup 在非 Unix 平台不建立进程组：这些平台不是首版支持的目标，
// 这里只保证编译通过，取消语义仍由 Runner 契约（等子进程退出）保证。
func setProcessGroup(*exec.Cmd) {}

// wasInterrupted 在不支持 Unix 信号的平台不推测取消。
func wasInterrupted(*exec.ExitError) bool { return false }

// signalProcessGroup 在非 Unix 平台只能终止直接子进程。
func signalProcessGroup(cmd *exec.Cmd, sig os.Signal) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(sig)
}
