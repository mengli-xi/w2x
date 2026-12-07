package session

import (
	"path/filepath"
	"regexp"
	"time"

	"w2x/internal/process"
	"w2x/internal/storage"
)

// timestampLayout 是持久化时间的唯一格式：UTC、毫秒精度、Z 结尾。
//
// 允许任意 ISO 变体会让同一时刻出现多种写法，破坏 createdAt/updatedAt 的可比性，也让两版 state 的
// 时间字段无法逐字比较。
const timestampLayout = "2006-01-02T15:04:05.000Z"

var (
	// digestPattern 是 SHA-256 小写 hex。
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// safeIDPattern 是 candidateId/attemptId/roundId 这类内部标识的语法。
	safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// protocolPattern 是 plugin/协议名的语法。
	protocolPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

// ValidSessionID 判断字符串是否为独立 lowercase UUID v4。
//
// state 目录名、selector 与 name 的排除规则共用这一个语法；大小写或版本别名会让同一 Session
// 出现两个路径。
func ValidSessionID(id string) bool { return storage.IsUUIDv4(id) }

// ValidSessionName 判断字符串是否满足公开的 session name 语法。
//
// 语法复用 internal/storage 的 name 锁资源校验，避免本包与锁路径各写一份正则而逐渐分叉；
// UUID 形状的值额外排除，因为它被保留给不可变 Session id（`SESSION_NAME_RESERVED`）。
func ValidSessionName(name string) bool {
	if name == "" || storage.IsUUIDv4(name) {
		return false
	}
	return storage.SessionNameLockResource(name).Validate() == nil
}

// ValidRecordName 判断 durable state 里引用的 Record name 是否合法。
//
// 文法由 `internal/storage` 单点提供（与 `internal/config/name` 共用）：Record name 同时是
// `records/<name>` 的单段路径 identity，state 里的指针不能比创建路径上的校验更宽松。
func ValidRecordName(value string) bool { return storage.IsRecordName(value) }

// ValidDigest 判断字符串是否为小写 SHA-256 hex。
func ValidDigest(value string) bool { return digestPattern.MatchString(value) }

// ValidSafeID 判断内部标识是否满足有界安全字符集。
func ValidSafeID(value string) bool { return safeIDPattern.MatchString(value) }

// ValidProtocol 判断 protocol/plugin 名是否满足封闭语法。
func ValidProtocol(value string) bool { return protocolPattern.MatchString(value) }

// ValidTimestamp 判断时间是否为 canonical UTC 毫秒字符串。
func ValidTimestamp(value string) bool {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return false
	}
	return parsed.UTC().Format(timestampLayout) == value
}

// ValidProcessStartID 判断持久化 token 是否是本版本已知 scheme 的精确语法。
//
// 未知 scheme 或损坏的已知 token 都不算有效证据：它们既不能授权 signal，也不能被当作 PID 复用；
// 写进 state 之后会让恢复路径无法判定所有权。
func ValidProcessStartID(value string) bool {
	return process.ParseProcessStartID(value).Status == process.TokenKnown
}

// ValidAbsolutePath 判断值是否是可持久化的绝对路径。
//
// 只做语法与长度检查，不解析符号链接：路径 authority 由安装发现阶段固定，状态层不猜真实路径。
func ValidAbsolutePath(value string) bool {
	if value == "" || len(value) > MaxPathBytes {
		return false
	}
	return filepath.IsAbs(value)
}

// FormatTimestamp 把一个时刻格式化为持久化时间。
func FormatTimestamp(t time.Time) string { return t.UTC().Format(timestampLayout) }
