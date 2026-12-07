//go:build !darwin && !linux

package lock

import "os"

// syncLockFile 在其它平台保持原有 File.Sync 行为，不猜测平台同步语义。
func syncLockFile(file *os.File) error { return file.Sync() }
