//go:build !darwin && !linux

package install

import (
	"errors"
	"os"
	"os/exec"
)

// IsTerminal 在首版支持平台之外不推测终端能力。
func IsTerminal(*os.File) bool { return false }

// prepareTerminal 不在首版支持平台之外模拟控制终端语义。
func prepareTerminal(_ *exec.Cmd, terminal *os.File) (func() error, error) {
	if terminal != nil {
		return nil, errors.New("interactive terminal is unsupported on this platform")
	}
	return func() error { return nil }, nil
}
