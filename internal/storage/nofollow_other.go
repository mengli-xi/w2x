//go:build !unix

package storage

import "syscall"

// openNoFollow 在非 unix 平台没有等价常量；reader 仍会用 lstat 与已打开 handle 的 Stat 双重校验。
const openNoFollow = 0

// errnoNames 在非 unix 平台留空，ReasonOf 退化为 ERRNO_<number>。
var errnoNames = map[string]syscall.Errno{}
