//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly)

package lock

import "os"

// gateFileLockSupported 表示本平台不提供 flock，闸门退化为无操作。
//
// 这些平台上仍保留有界重试与 canonical 证据检查（owner 证明、quarantine、stale 回收），只是同一
// 资源上同时起步的竞争者无法真正排队，可能需要更多重试才能收敛；不影响“不会有两个 writer 同时
// 进入临界区”的保证。
const gateFileLockSupported = false

// gateFileOpenFlags 在无 flock 的平台上不会用到（acquireResourceGate 直接返回空闸门）。
const gateFileOpenFlags = os.O_CREATE | os.O_RDWR

// tryLockGate 在无 flock 的平台上总是成功：没有闸门可供竞争。
func tryLockGate(*os.File) error { return nil }

// unlockGate 是无操作。
func unlockGate(*os.File) {}
