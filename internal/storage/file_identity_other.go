//go:build !unix

package storage

import "os"

// FileIdentity 在非 unix 平台无法给出 (dev, ino)。
//
// 返回 ok=false 时必须按“无法证明目录项稳定”处理，而不是假设它没变：这条判据存在的意义就是
// 拒绝猜测，退化成“总是相同”会让 RECORD_CHANGED 的保护在那些平台上静默失效。
func FileIdentity(os.FileInfo) (uint64, uint64, bool) { return 0, 0, false }
