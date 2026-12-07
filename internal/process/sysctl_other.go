//go:build !darwin

package process

import "errors"

// 非 darwin 不链接 darwin ABI；生产按 runtime.GOOS 分发，不会走到这些读取函数。
func readDarwinBootSession() (string, error) {
	return "", errors.New("process: darwin sysctl unavailable")
}

func readDarwinProcess(int) (darwinBirth, error) {
	return darwinBirth{}, errors.New("process: darwin sysctl unavailable")
}
