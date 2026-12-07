package session

import (
	"w2x/internal/protocol"
	"w2x/internal/storage/lock"
)

// 稳定错误码。
//
// `SESSION_STATE_SCHEMA_INVALID` 表示状态文件不可信，不必按内部 reason 细分错误码。
// 纯文件系统层面的不安全/失败仍返回 `SESSION_STATE_IO_FAILED` 并带 reasonCode。
const (
	// CodeStateSchemaInvalid 表示 durable state 或 name 记录的 schema 不可信（含超限）。
	CodeStateSchemaInvalid = "SESSION_STATE_SCHEMA_INVALID"
	// CodeStateTransitionInvalid 表示 lifecycle 迁移违反持久化不变量。
	CodeStateTransitionInvalid = "SESSION_STATE_TRANSITION_INVALID"
	// CodeNameIndexCorrupt 表示 name 索引与 state 交叉校验不一致。
	CodeNameIndexCorrupt = "SESSION_NAME_INDEX_CORRUPT"
	// CodeSelectorInvalid 表示 selector（含 W2X_SESSION）不是合法 UUID 或 name。
	CodeSelectorInvalid = "SESSION_SELECTOR_INVALID"
	// CodeNameInvalid 表示 `session new` 的 name 不满足公开语法。
	CodeNameInvalid = "SESSION_NAME_INVALID"
	// CodeNameReserved 表示 name 是 UUID 形状，保留给不可变 Session id。
	CodeNameReserved = "SESSION_NAME_RESERVED"
	// CodeTargetRequired 表示完全没有目标来源。
	CodeTargetRequired = "SESSION_TARGET_REQUIRED"
	// CodeNotFound 表示 selector 解析不到任何 state 或 name 记录。
	CodeNotFound = "SESSION_NOT_FOUND"
	// CodeAlreadyKilled 表示 UUID 只命中一条已完成的 kill 回执。
	CodeAlreadyKilled = "SESSION_ALREADY_KILLED"
	// CodeKillInProgress 表示 UUID 命中未完成的 kill 回执。
	CodeKillInProgress = "SESSION_KILL_IN_PROGRESS"
	// CodeCreationInProgress 表示 name 已 reserved，但初始 state 还没发布。
	CodeCreationInProgress = "SESSION_CREATION_IN_PROGRESS"
	// CodeWorkspaceBindingCorrupt 表示 workspace attachment 与目标 state 不一致。
	CodeWorkspaceBindingCorrupt = "SESSION_WORKSPACE_BINDING_CORRUPT"
	// CodeActiveRound 表示 Session 上有一个 open Round，stop 必须先由 record 命令收敛它。
	//
	// 它同时是 lifecycle 拒绝码与 query 的 item warning code：同一个 durable 事实必须在两个命令里
	// 使用同一个机器可读码。
	CodeActiveRound = "SESSION_ACTIVE_ROUND"
	// HintFinishActiveRound 是“先收敛 open Round”的 hint code。
	//
	// 携带 `record stop <record>` 的可执行 argv：这是已实现且唯一正确的下一步。
	HintFinishActiveRound = "SESSION_ACTIVE_ROUND_FINISH"
	// CodeStateConflict 表示 revision CAS 不匹配，本次写入被拒绝。
	CodeStateConflict = "SESSION_STATE_CONFLICT"
	// CodeStateIOFailed 与 internal/storage/lock 共用同一个“文件系统层面失败”code。
	CodeStateIOFailed = lock.CodeStateIOFailed
	// CodeLockNotHeld 表示写入方无法证明自己持有对应锁；与 lock 包的 SESSION_LOCK_LOST 一致。
	CodeLockNotHeld = lock.CodeLockLost
	// CodeNotRunning 表示命令只允许 running Session。
	//
	// 它与 rules/values/record/traffic 的 `SESSION_NOT_RUNNING` 是同一个稳定码：Agent 只需要一个
	// “先 start”的信号，不需要按命令区分原因。那些包各自持有同名字符串，本处只给 session 自己的
	// 只读查询使用，不做跨包重构。
	CodeNotRunning = "SESSION_NOT_RUNNING"
)

// stateSchemaError 构造 schema 无效错误。
//
// details 只放字段路径或稳定 reason，不回显字段值：状态文件里可能出现 nonce、端口或本地路径。
// hint 固定指向“删除旧开发数据后重新 session new”，不暗示就地修复。
func stateSchemaError(field, reason string) *protocol.Error {
	details := protocol.Object{}
	if field != "" {
		details["field"] = field
	}
	if reason != "" {
		details["reason"] = reason
	}
	return protocol.NewError(protocol.CategoryOperational, CodeStateSchemaInvalid, "Session state schema is invalid", details).
		WithHints(recreateStateHint())
}

// recreateStateHint 是 schema 无效的统一恢复建议。
//
// 不带结构化 command：hint 只描述要删除什么、重新执行什么，不假装旧数据可以迁移，也不伪造尚未实现
// 的命令入口。
func recreateStateHint() protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_STATE_RECREATE",
		Kind:    protocol.HintRecovery,
		Message: "State written by an older w2x build is not migrated. Delete that session's data under .w2x/go-v1 and run `w2x session new <name>` again.",
	}
}

// transitionInvalidError 构造迁移非法错误。
func transitionInvalidError(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryInternal, CodeStateTransitionInvalid,
		"Session state transition is invalid", protocol.Object{"reason": reason})
}

// nameIndexCorruptError 构造 name 索引损坏错误。
func nameIndexCorruptError(name, reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeNameIndexCorrupt,
		"Session name index is inconsistent", protocol.Object{"name": name, "reason": reason})
}
