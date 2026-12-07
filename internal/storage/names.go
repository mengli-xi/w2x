package storage

// 本文件放置“name 同时是路径段 identity”的文法判据。
//
// 这些判据被 storage 自己的锁资源、`internal/session` 的 durable state 与 `internal/config/name`
// 的公开输入校验共用：只要两处写法不一致，就会出现“能创建却读不回来”的 Session/Record 名字。

// IsRecordName 判断字符串是否可以作为 Record name（单段路径 identity）。
//
// 文法与 session name 相同（小写字母数字与内部连字符，1–64 字节），但额外排除 UUID v4 形状：
// Record 没有不可变 UUID identity，允许这种名字会让调用方误以为存在一个可寻址的 UUID。
func IsRecordName(value string) bool {
	return isSessionName(value) && !IsUUIDv4(value)
}
