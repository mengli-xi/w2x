package storage

import (
	"bytes"
	"io"
)

// AtomicCreatePrivateFileGuarded 先写完整的私有 inode，再排他发布；fence 在发布前复核调用方的锁与前提。
//
// temp 与 canonical 在同一 owned 目录；temp 创建不单独同步目录。rename 是内容提交点，之后的
// 目录 fsync 是 durability barrier。barrier 失败返回 DurabilityError，不删除已发布 canonical。
// 目标已存在（包括链接）一律拒绝，不比较正文，也不覆盖。锁 owner 仍使用原 O_EXCL 协议。
func AtomicCreatePrivateFileGuarded(target string, data []byte, fence func() error) error {
	return atomicCreatePrivateFile(target, bytes.NewReader(data), SyncDirectory, fence)
}

// atomicCreatePrivateFile 与替换 writer 共用写入/fsync 顺序，只把提交点换成内核排他 rename。
func atomicCreatePrivateFile(target string, content io.Reader, syncDir func(string) error, fence func() error) error {
	return atomicWriteFile(target, content, syncDir, fence, func(string) error { return nil }, RenameNoReplace)
}
