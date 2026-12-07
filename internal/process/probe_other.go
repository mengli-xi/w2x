//go:build !unix

package process

import "errors"

// probeExistence 在不支持 signal 0 的平台无法探测进程存在性。
func probeExistence(int) error { return errors.New("process: existence probe unsupported") }

// isMissingProcessError 在非 unix 平台永远不成立：不能证明 missing。
func isMissingProcessError(error) bool { return false }

// isPermissionError 在非 unix 平台没有对应 errno。
func isPermissionError(error) bool { return false }
