package definition

import (
	"w2x/internal/config/name"
	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/storage/lock"
)

// 定义命令的稳定错误码。
//
// Agent 依赖 code 而不是文本；details 只放稳定 reason、上限或作用域，不回显 Rule/Value 正文。
const (
	// CodeSessionBusy 表示 durable lifecycle（或 Round claim）不允许当前操作。
	CodeSessionBusy = "SESSION_BUSY"
	// CodeSessionCreationCommitPending 表示 `session new` 的收尾还没完成。
	CodeSessionCreationCommitPending = "SESSION_CREATION_COMMIT_PENDING"
	// CodeSessionNewRecoveryRequired 表示 origin=new 的 needs-recovery。
	CodeSessionNewRecoveryRequired = "SESSION_NEW_RECOVERY_REQUIRED"
	// CodeSessionRulesLocked 表示 active Round 期间禁止修改 Session 作用域。
	CodeSessionRulesLocked = "SESSION_RULES_LOCKED"
	// CodeSessionNotRunning 表示命令只允许 running Session。
	CodeSessionNotRunning = "SESSION_NOT_RUNNING"
	// CodeRecordActive 表示目标 Record 正在运行，`--force` 也不能删除。
	CodeRecordActive = "RECORD_ACTIVE"
	// CodeRecordHasRounds 表示目标 Record 有 Round 历史，必须显式 `--force`。
	CodeRecordHasRounds = "RECORD_HAS_ROUNDS"
	// CodeRecordLimitExceeded 表示本 Session 的 Record 数量已达上限。
	CodeRecordLimitExceeded = "RECORD_LIMIT_EXCEEDED"
	// CodeRoundStateInvalid 表示 Round 账本/锚点与定义不一致，禁止拼装半成功结果。
	CodeRoundStateInvalid = "ROUND_STATE_INVALID"
)

// 注解使用的稳定 warning code。
const (
	// WarningAttachmentRecovered 与 internal/session/lifecycle 的同一事实共用 code。
	WarningAttachmentRecovered = "SESSION_ATTACHMENT_RECOVERED"
	// WarningRecoveryRequired 表示 canonical 组合还没有完全 materialized。
	WarningRecoveryRequired = "RULES_RECOVERY_REQUIRED"
	// WarningRecordQuarantineCleanupFailed 表示 Record 已删除但 quarantine 残留未清干净。
	WarningRecordQuarantineCleanupFailed = "RECORD_QUARANTINE_CLEANUP_FAILED"
)

// sessionLifecycleError 把 lifecycle 过渡态折算成稳定错误。
func sessionLifecycleError(sessionID string, state lifecycleStatus, reason string) *protocol.Error {
	details := protocol.Object{"sessionId": sessionID, "lifecycle": string(state)}
	if reason != "" {
		details["reasonCode"] = reason
	}
	return protocol.NewError(protocol.CategoryOperational, CodeSessionBusy,
		"Session Rules state is unavailable during this lifecycle transition", details)
}

// lifecycleStatus 是只用于错误 details 的 lifecycle 字符串。
type lifecycleStatus string

// ruleNotFoundError 构造 Rule 不存在错误（rules 的稳定 code）。
func ruleNotFoundError(ruleName string) error {
	return protocol.NewError(protocol.CategoryOperational, "RULE_NOT_FOUND", "Rule does not exist",
		protocol.Object{"name": ruleName})
}

// recordNotFoundError 构造 Record 不存在错误（与 store 的 code 一致）。
func recordNotFoundError(recordName string) error {
	return protocol.NewError(protocol.CategoryOperational, store.CodeRecordNotFound, "Record was not found",
		protocol.Object{"recordName": recordName})
}

// sessionNotFoundError 构造目标消失错误。
func sessionNotFoundError(sessionID string) error {
	return protocol.NewError(protocol.CategoryOperational, "SESSION_NOT_FOUND", "Session was not found",
		protocol.Object{"sessionId": sessionID})
}

// sessionRulesLockedError 构造 active Round 期间修改 Session 作用域的错误。
func sessionRulesLockedError(recordName, roundID string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeSessionRulesLocked,
		"Session Rules cannot change during an active Round",
		protocol.Object{"recordName": recordName, "roundId": roundID})
}

// activeRoundBusyError 构造“active Round 的 claim 不允许该操作”的错误。
func activeRoundBusyError(recordName, reason string) error {
	details := protocol.Object{"reasonCode": reason}
	if recordName != "" {
		details["recordName"] = recordName
	}
	return protocol.NewError(protocol.CategoryOperational, CodeSessionBusy,
		"Active Round lifecycle does not admit this operation", details)
}

// recordActiveError 构造删除 active Record 的错误。
func recordActiveError(recordName string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordActive,
		"Active Record cannot be removed", protocol.Object{"recordName": recordName})
}

// recordHasRoundsError 构造“有历史需要 --force”的错误。
func recordHasRoundsError(recordName string, roundCount int) error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordHasRounds,
		"Record has Round history; retry with --force",
		protocol.Object{"recordName": recordName, "roundCount": roundCount})
}

// recordLimitError 构造 Record 数量超限错误。
func recordLimitError(maximum int) error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordLimitExceeded,
		"Session already has the maximum number of Records", protocol.Object{"maximum": maximum})
}

// sessionNotRunningError 构造“只允许 running”的错误。
func sessionNotRunningError(sessionID string, status lifecycleStatus) error {
	return protocol.NewError(protocol.CategoryOperational, CodeSessionNotRunning,
		"Rules rebuild requires a running Session",
		protocol.Object{"sessionId": sessionID, "lifecycle": string(status)})
}

// roundLedgerUnavailableError 构造“本版本读不到 Round 账本”的错误。
//
// 它只在 record.json 已经记录了 Round 历史时出现：把 lastRound 报成 null 会让 Agent 误以为
// 这一轮从未存在。Round 账本读取属于后续包，届时替换这里。
func roundLedgerUnavailableError(recordName string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeRoundStateInvalid,
		"Round ledger cannot be read by this build",
		protocol.Object{"recordName": recordName, "reasonCode": "ROUND_LEDGER_UNAVAILABLE"})
}

// recordNameInvalidError 复用 name 包的稳定 usage 错误。
func recordNameInvalidError() error { return name.RecordNameInvalidError() }

// argumentInvalidError 构造 Values 输入源二选一的 usage 错误。
func argumentInvalidError(reason string, details protocol.Object) error {
	payload := protocol.Object{"reason": reason}
	for key, value := range details {
		payload[key] = value
	}
	return protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid,
		"Command arguments are invalid", payload)
}

// fileUnreadableError 构造 `--file`/apply 文件读取失败错误。
//
// 不可读与非 regular file 都不是内容问题，因此沿用 CLI_ARGUMENT_INVALID 并用 argument 区分来源。
func fileUnreadableError(argument, reason string) error {
	return argumentInvalidError(reason, protocol.Object{"argument": argument})
}

// fileTooLargeError 构造文件超过 domain 上限错误。
//
// limit 区分 applyFileBytes / valueBytes：两者属于不同 domain，恢复建议也不同（拆规则 vs 换 --file 引用）。
func fileTooLargeError(code, limit string, maximum int) error {
	return protocol.NewError(protocol.CategoryUsage, code, "Input file exceeds the configured limit",
		protocol.Object{"limit": limit, "maximum": maximum})
}

// managedFormLimitError 把 Whistle 的 3 MiB form 上限折算成 Values domain 的 limit 错误。
//
// 它必须在任何 Whistle effect 之前返回：超限时 Whistle 会在 handler 前 413，本地预检让调用方拿到
// 确定性失败而不是“可能没生效”。
func managedFormLimitError(limit string, maximum, actual int) error {
	details := protocol.Object{"limit": limit, "maximum": maximum}
	if actual > 0 {
		details["actual"] = actual
	}
	return protocol.NewError(protocol.CategoryUsage, values.CodeLimitExceeded,
		"Encoded managed Rules list exceeds the Whistle request limit", details)
}

// lockReleaseWarning 构造锁释放失败 warning。
func lockReleaseWarning(reason string) protocol.Warning {
	return protocol.Warning{
		Code:    lock.CodeReleaseFailed,
		Message: "Session mutation lock could not be released safely.",
		Details: protocol.Object{"reasonCode": reason},
	}
}

// attachmentRecoveredWarning 构造“解析目标前收敛了 attachment 事务” warning。
func attachmentRecoveredWarning() protocol.Warning {
	return protocol.Warning{
		Code:    WarningAttachmentRecovered,
		Message: "Recovered a previous workspace attachment transaction before resolving the target.",
	}
}

// recoveryRequiredWarning 构造 pending materialization 的只读 warning。
func recoveryRequiredWarning(recordName string) protocol.Warning {
	details := protocol.Object{"recoveryRequired": true, "scope": "session"}
	if recordName != "" {
		details["scope"] = "record"
		details["recordName"] = recordName
	}
	return protocol.Warning{
		Code:    WarningRecoveryRequired,
		Message: "Canonical Rules and Values are not fully materialized and require recovery.",
		Details: details,
	}
}

// quarantineCleanupWarning 构造 quarantine 清理未完成 warning。
func quarantineCleanupWarning(recordName string) protocol.Warning {
	return protocol.Warning{
		Code:    WarningRecordQuarantineCleanupFailed,
		Message: "Record was removed, but quarantine cleanup did not finish.",
		Details: protocol.Object{"recordName": recordName},
	}
}

// canonicalInvalidError 复用 store 的 canonical 状态错误码。
func canonicalInvalidError(recordName, reason string) error {
	return protocol.NewError(protocol.CategoryOperational, store.CodeCanonicalStateInvalid,
		"Canonical Rules and Values state is invalid", protocol.Object{
			"scope":      scopeName(recordName),
			"recordName": recordName,
			"reasonCode": reason,
		})
}

// scopeName 返回公开的 scope 名。
func scopeName(recordName string) string {
	if recordName == "" {
		return "session"
	}
	return "record"
}

// Round 生命周期新增的稳定错误码与构造器（检查点 2 / WP6）。
//
// 它们只表达 Round 自身的事实：哪个 Record、哪一轮、缺什么证据。底层 canonical 状态错误继续复用
// store 的 RULES_CANONICAL_STATE_INVALID，不另造一套“配置损坏”的说法。
const (
	// CodeRecordRoundLimitExceeded 表示该 Record 的 Round 历史已达上限。
	CodeRecordRoundLimitExceeded = "RECORD_ROUND_LIMIT_EXCEEDED"
	// CodeRecordNotActive 表示目标 Record 没有 active Round。
	CodeRecordNotActive = "RECORD_NOT_ACTIVE"
	// CodeRecordAlreadyActive 表示目标 Record 已经有一轮 open Round。
	CodeRecordAlreadyActive = "RECORD_ALREADY_ACTIVE"
	// CodeRoundCleanupUnproven 表示 Whistle 不可达且进程消失未被证明，无法离线收敛。
	CodeRoundCleanupUnproven = "ROUND_CLEANUP_UNPROVEN"
)

// recordRoundLimitError 构造 Round 历史超限错误。
func recordRoundLimitError(recordName string, limit int) error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordRoundLimitExceeded,
		"Record Round history limit has been reached",
		protocol.Object{"recordName": recordName, "limit": limit})
}

// recordNotActiveError 构造“目标 Record 没有 active Round”错误。
func recordNotActiveError(recordName string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordNotActive,
		"Record has no active Round", protocol.Object{"recordName": recordName})
}

// recordAlreadyActiveError 构造“目标 Record 已有 open Round”错误。
func recordAlreadyActiveError(recordName, roundID string, phase string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecordAlreadyActive,
		"Record already has an open Round",
		protocol.Object{"recordName": recordName, "roundId": roundID, "roundPhase": phase})
}

// sessionActiveRoundError 构造“其他 Record 已持有 open Round”错误。
func sessionActiveRoundError(recordName, roundID string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeSessionBusy,
		"Session already has an active Round",
		protocol.Object{"recordName": recordName, "roundId": roundID, "reasonCode": "SESSION_ACTIVE_ROUND"}).
		WithHints(protocol.Hint{
			Code:    "RECORD_FINISH_ACTIVE_ROUND",
			Kind:    protocol.HintNextStep,
			Message: "Finish or abort the open Round before starting another one.",
			Command: protocol.HintCommandOrNil([]string{"record", "stop"}, recordName),
		})
}

// roundStateInvalidError 构造 Round 账本/phase 不可信错误。
//
// details 只给 safe round ID、phase 与稳定 reason：routing generation、checkpoint 与所有权证据属于
// 内部事实。
func roundStateInvalidError(recordName, roundID, phase, reason string) *protocol.Error {
	details := protocol.Object{"reasonCode": reason}
	if recordName != "" {
		details["recordName"] = recordName
	}
	if roundID != "" {
		details["roundId"] = roundID
	}
	if phase != "" {
		details["roundPhase"] = phase
	}
	return protocol.NewError(protocol.CategoryOperational, CodeRoundStateInvalid,
		"Round state is unavailable or invalid", details)
}

// recordStopUnhealthyError 把“Whistle 不健康”折算成 `record stop` 的错误并附 abort hint。
//
// 主错误保留原始的 SESSION_RUNNING_UNHEALTHY 事实，hint 指向唯一的离线收敛入口 `record abort`。
func recordStopUnhealthyError(recordName string, cause error) error {
	base := protocol.NewError(protocol.CategoryOperational,
		CodeSessionNotRunning, "Record stop requires a healthy running session",
		protocol.Object{"recordName": recordName, "reasonCode": "SESSION_UNHEALTHY"})
	if typed := protocol.FromError(cause); typed != nil {
		base.Code = typed.Code
		base.Message = typed.Message
		for key, value := range typed.Details {
			base.Details[key] = value
		}
	}
	base.Details["recordName"] = recordName
	base.Details["recoveryRequired"] = false
	return base.WithHints(recordAbortHint(recordName))
}

// roundCleanupUnprovenError 构造“无法离线收敛”的错误。
//
// 它只在 Whistle 不可用、且进程消失未被证明时出现：unknown 不授权本地清理，也不伪造终态。
func roundCleanupUnprovenError(recordName, roundID, reason string, cause error) error {
	details := protocol.Object{
		"recordName": recordName, "roundId": roundID, "reasonCode": reason,
	}
	if typed := protocol.FromError(cause); typed != nil {
		details["causeCode"] = typed.Code
	}
	return protocol.NewError(protocol.CategoryOperational, CodeRoundCleanupUnproven,
		"Round cleanup cannot be proven while the Whistle instance is unavailable", details).
		WithHints(protocol.Hint{
			Code:    "SESSION_STATUS_CHECK",
			Kind:    protocol.HintDiagnostic,
			Message: "Check the session state; converge the session lifecycle before retrying the Round abort.",
		})
}

// recordAbortHint 指向 `record abort <name>`（唯一离线收敛入口）。
func recordAbortHint(recordName string) protocol.Hint {
	return protocol.Hint{
		Code:    "RECORD_ABORT_ROUND",
		Kind:    protocol.HintRecovery,
		Message: "If Whistle is gone, converge this Round offline with `w2x record abort " + recordName + "`.",
		Command: protocol.HintCommandOrNil([]string{"record", "abort"}, recordName),
	}
}

// sessionStopHint 指向 `session stop <uuid>`：离线 abort 之后实例已消失，必须先 stop 再 start 才能
// 让记录清理与规则基线收敛。
func sessionStopHint(sessionID string) *protocol.Hint {
	return &protocol.Hint{
		Code:    "SESSION_STOP_AFTER_ABORT",
		Kind:    protocol.HintNextStep,
		Message: "The Whistle instance is gone; stop the session, then start it to clear the leftover Record list.",
		Command: protocol.HintCommandOrNil([]string{"session", "stop"}, sessionID),
	}
}

// sessionRequiresRunningError 构造“该操作只允许 running Session”的错误。
func sessionRequiresRunningError(sessionID string, lifecycle lifecycleStatus, message string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeSessionNotRunning, message,
		protocol.Object{"sessionId": sessionID, "lifecycle": string(lifecycle)})
}
