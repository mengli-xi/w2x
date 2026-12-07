package proc

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
)

// AllocatePort 在 0.0.0.0 上 listen-on-zero 取一个候选端口后立即释放。
//
// 使用 tcp4 与 Whistle 的 `-H 0.0.0.0` 对齐；只探测 loopback 会漏掉仅在 wildcard 上冲突的
// 情况。probe 与真正 start 之间的 TOCTOU 由上层 candidate retry 处理，不在本函数内 sleep。
func AllocatePort() (int, error) {
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		return 0, fmt.Errorf("proc: allocate port: %w", err)
	}
	defer func() { _ = listener.Close() }()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || address.Port < 1 || address.Port > 65535 {
		return 0, errors.New("proc: allocated port is invalid")
	}
	return address.Port, nil
}

// IsPortAvailable 在 0.0.0.0 上探测显式端口是否可绑定。
//
// 只有 EADDRINUSE 折算成 false；其他错误原样返回，避免把权限/地址问题误报成端口占用。
func IsPortAvailable(port int) (bool, error) {
	if port < 1 || port > 65535 {
		return false, errors.New("proc: port must be 1..65535")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return false, nil
		}
		return false, fmt.Errorf("proc: probe port %d: %w", port, err)
	}
	_ = listener.Close()
	return true, nil
}
