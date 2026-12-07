package store

import (
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 稳定错误码。
//
// 它们与既有 Session 状态码分开：Rules/Values 的损坏不应把 Agent 引向“删除整个 Session”，而应
// 指向 canonical 配置自身；文件系统层面的失败仍单独给出，便于区分“内容不可信”和“磁盘/权限问题”。
const (
	// CodeCanonicalStateInvalid 表示 canonical 配置缺失、schema 不可信或交叉引用不一致。
	CodeCanonicalStateInvalid = "RULES_CANONICAL_STATE_INVALID"
	// CodeStateIOFailed 表示配置文件的文件系统操作失败（不含 schema 判定）。
	CodeStateIOFailed = "RULES_STATE_IO_FAILED"
	// CodeSnapshotUnstable 表示读取期间 HEAD 持续变化，无法取得一致的 Rules/Values 组合。
	CodeSnapshotUnstable = "RULES_SNAPSHOT_UNSTABLE"
)

// stateInvalidError 构造“canonical 状态不可信”错误。
//
// details 只放字段路径与稳定 reason，不回显文件内容：Rule/Value 正文可能包含业务配置。
func stateInvalidError(field, reason string) *protocol.Error {
	details := protocol.Object{}
	if field != "" {
		details["field"] = field
	}
	if reason != "" {
		details["reasonCode"] = reason
	}
	return protocol.NewError(protocol.CategoryOperational, CodeCanonicalStateInvalid,
		"Canonical Session Rules/Values state is invalid or unavailable", details)
}

// stateIOError 构造文件系统层面的稳定错误。
func stateIOError(operation, reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeStateIOFailed,
		"Session Rules/Values state operation failed",
		protocol.Object{"operation": operation, "reasonCode": reason})
}

// snapshotUnstableError 构造“读取期间持续变化”错误，并给出重试 hint。
func snapshotUnstableError() *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeSnapshotUnstable,
		"Rules and Values changed while they were being read", protocol.Object{}).
		WithHints(protocol.Hint{
			Code:    "RULES_RETRY_READ",
			Kind:    protocol.HintRecovery,
			Message: "Retry the read after concurrent Rules or Values changes finish.",
		})
}

// lockNotHeldError 构造“无法证明持有锁”的错误。
func lockNotHeldError(resource storage.LockResource, reason string) *protocol.Error {
	details := protocol.Object{"resourceKind": string(resource.Kind), "reasonCode": reason}
	if resource.Validate() == nil && resource.Kind == storage.LockResourceSession {
		details["sessionId"] = resource.SessionID
	}
	return protocol.NewError(protocol.CategoryOperational, lock.CodeLockLost,
		"Session mutation lock ownership was not proven", details)
}

// Record 定义层面的稳定错误码。
//
// 它们与 Rules 的 canonical 错误分开：Record 缺失/重名/读取期间被替换都是命令层要直接映射的
// 公开事实（RECORD_NOT_FOUND / RECORD_NAME_IN_USE / RECORD_CHANGED），不是“配置损坏”。
const (
	// CodeRecordNotFound 表示目标 Record 子树不存在。
	CodeRecordNotFound = "RECORD_NOT_FOUND"
	// CodeRecordNameInUse 表示同 Session 内已有同名 Record。
	CodeRecordNameInUse = "RECORD_NAME_IN_USE"
	// CodeRecordChanged 表示 lock-free 读取期间 Record 目录身份发生变化，调用方应重试。
	CodeRecordChanged = "RECORD_CHANGED"
)

// recordNotFoundError 构造“Record 不存在”错误。
func recordNotFoundError(recordName string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordNotFound, "Record was not found",
		protocol.Object{"recordName": recordName})
}

// recordNameInUseError 构造同名 Record 冲突错误。
func recordNameInUseError(recordName string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordNameInUse, "Record name is already in use",
		protocol.Object{"recordName": recordName})
}

// recordChangedError 构造“读取期间 Record 被替换”错误。
//
// details 只给 recordName：这里的语义是“完整旧或完整新都可能，但没有一个能证明稳定”，不是数据损坏。
func recordChangedError(recordName string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordChanged,
		"Record changed while it was being read", protocol.Object{"recordName": recordName}).
		WithHints(protocol.Hint{
			Code:    "RECORD_RETRY_READ",
			Kind:    protocol.HintRecovery,
			Message: "Retry the command after the concurrent Record change finishes.",
		})
}
