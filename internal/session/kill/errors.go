package kill

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/killstore"
	"w2x/internal/storage/lock"
)

// 本包对外发布或复用的稳定错误码。
//
// 同一个事实在不同命令里必须给出同一个机器可读码：kill 复用 session 包的
// SESSION_NOT_FOUND/SESSION_ALREADY_KILLED/SESSION_KILL_IN_PROGRESS 与 lock 包的 SESSION_LOCKED，
// 只补充 kill 自己产生的语义。
const (
	// CodeBusy 表示目标回执的 claim 仍属于一个可证明存活的进程。
	CodeBusy = killstore.CodeBusy
	// CodeKillInProgress 表示目标 Session 正在被永久删除。
	CodeKillInProgress = session.CodeKillInProgress
	// CodeAlreadyKilled 表示 UUID 已永久删除（幂等 retry）。
	CodeAlreadyKilled = session.CodeAlreadyKilled
	// CodeNotFound 表示目标从未存在。
	CodeNotFound = session.CodeNotFound
	// CodeOwnershipUnproven 表示无法证明进程/storage 归属，因此没有做任何 destructive mutation。
	CodeOwnershipUnproven = "SESSION_OWNERSHIP_UNPROVEN"
	// CodeKillIncomplete 表示 killing 已提交，但本次预算内无法证明清理完成。
	CodeKillIncomplete = "SESSION_KILL_INCOMPLETE"
	// CodeSharedByWorkspaces 表示多个 workspace 仍绑定目标，且没有 --force。
	CodeSharedByWorkspaces = "SESSION_SHARED_BY_WORKSPACES"
	// CodeUnsafePath 表示删除候选路径不满足 basename/containment/non-symlink 校验。
	CodeUnsafePath = "SESSION_KILL_UNSAFE_PATH"
	// CodeNameIndexCorrupt 表示 name 索引与回执事实不一致。
	CodeNameIndexCorrupt = session.CodeNameIndexCorrupt
	// CodeProcessIdentityUnavailable 表示拿不到 claim 需要的 birth identity。
	CodeProcessIdentityUnavailable = lock.CodeProcessIdentityUnavailable
	// CodeStateConflict 表示 session state 在本次 kill 期间被改写。
	CodeStateConflict = session.CodeStateConflict
	// CodeLockReleaseFailed 与 lock 包的释放失败码一致。
	CodeLockReleaseFailed = lock.CodeReleaseFailed
	// CodeCancelled 与框架的取消错误码一致。
	CodeCancelled = protocol.CodeCancelled
)

// CodeKilled 是成功 kill 的 attempt outcome code（不是错误）。
const CodeKilled = "SESSION_KILLED"

// 成功路径 warning 的稳定 code。
const (
	// WarningAlreadyKilled 表示 UUID 已删除，本次调用只是幂等 retry。
	WarningAlreadyKilled = "SESSION_ALREADY_KILLED"
	// WarningProcessAlreadyGone 表示记录的进程已消失，因此 kill 没有发送 signal。
	WarningProcessAlreadyGone = "SESSION_PROCESS_ALREADY_GONE"
	// WarningLifecycleRecovered 表示本次调用收敛了上一次中断的 kill。
	WarningLifecycleRecovered = "SESSION_LIFECYCLE_RECOVERED"
	// WarningActiveRoundAborted 表示 kill 在不可逆 commit 中 fence 并 abort 了一个 open Round。
	WarningActiveRoundAborted = "SESSION_ACTIVE_ROUND_ABORTED"
	// WarningBindingsRecovered 表示索引不一致时用 bounded flat scan 补全了绑定证明。
	WarningBindingsRecovered = attach.WarningBindingsRecovered
	// WarningAttachmentsRecovered 表示 commit 前收敛了 pending attachment journal。
	WarningAttachmentsRecovered = attach.WarningAttachmentRecovered
	// WarningLockReleaseFailed 表示 Session 已删除，但 mutation 锁没有确认释放。
	WarningLockReleaseFailed = lock.CodeReleaseFailed
)

// operational 构造带安全 details 的 operational 错误。
func operational(code, message string, details protocol.Object) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, code, message, details)
}

// ownershipUnprovenError 构造“证明不成立、零副作用”的错误。
//
// details 只给稳定 reasonCode：nonce、PID 与内部路径都不出现在公开输出里。
func ownershipUnprovenError(sessionID, reasonCode string) *protocol.Error {
	details := protocol.Object{"sessionId": sessionID, "recoveryRequired": false}
	if reasonCode != "" {
		details["reasonCode"] = reasonCode
	}
	return operational(CodeOwnershipUnproven,
		"Whistle ownership could not be proven; nothing was signalled or deleted", details)
}

// unsafePathError 构造删除路径不安全错误。
func unsafePathError(sessionID, reasonCode string) *protocol.Error {
	return operational(CodeUnsafePath,
		"A kill deletion target failed its ownership/path checks; nothing was deleted",
		protocol.Object{"sessionId": sessionID, "reasonCode": reasonCode})
}

// killIncompleteError 构造 SESSION_KILL_INCOMPLETE。
//
// details 至少包含 sessionId/sessionName/operationId/completedSteps/pendingStep 与 retryable，
// hint 复用完整 kill argv（含原 --force），让 Agent 可以直接重试同一次删除。
func killIncompleteError(receipt killstore.Receipt, force bool, reasonCode string) *protocol.Error {
	details := protocol.Object{
		"sessionId":      receipt.SessionID,
		"sessionName":    receipt.SessionName,
		"operationId":    receipt.OperationID,
		"completedSteps": stepStrings(receipt.CompletedSteps),
		"attachmentsRemoved": receipt.Resources.WorkspaceBindings == killstore.StatusDeleted ||
			receipt.Resources.WorkspaceBindings == killstore.StatusSkipped,
		"retryable": true,
	}
	if receipt.PendingStep != nil {
		details["pendingStep"] = string(*receipt.PendingStep)
	} else {
		details["pendingStep"] = nil
	}
	if reasonCode != "" {
		details["reasonCode"] = reasonCode
	}
	if receipt.PendingStep != nil && *receipt.PendingStep == killstore.StepProcess {
		// 尚未调用 Stop 的预算/锁失败没有底层 residual；空数组与“已证明无残留”不是同一结论。
		details["residuals"] = []protocol.Object{}
	}
	return operational(CodeKillIncomplete,
		"Session kill is committed but its cleanup could not be proven complete", details).
		WithHints(killRetryHint(receipt.SessionID, force))
}

// killRetryHint 指向“同一个 UUID + 原 --force”的完整 kill argv。
//
// 自动生成的 retry 永远用 UUID：name 可能已经被新的 Session 占用，按 name 重试会命中错误对象。
func killRetryHint(sessionID string, force bool) protocol.Hint {
	extra := []string{sessionID}
	if force {
		extra = append(extra, "--force")
	}
	return protocol.Hint{
		Code:    "SESSION_RETRY_KILL",
		Kind:    protocol.HintRecovery,
		Message: "Retry the same kill for this UUID; it continues from the last verified batch.",
		Command: protocol.HintCommandOrNil([]string{"session", "kill"}, extra...),
	}
}

// killInProgressHint 指向 UUID retry（目标仍在 killing/已提交阶段）。
func killInProgressHint(sessionID string) protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_RETRY_KILL",
		Kind:    protocol.HintRecovery,
		Message: "Retry the kill with this UUID to continue the committed deletion.",
		Command: protocol.HintCommandOrNil([]string{"session", "kill"}, sessionID),
	}
}

// sharedWorkspacesError 构造多 workspace 保护错误。
func sharedWorkspacesError(sessionID string, count int, paths []string) *protocol.Error {
	details := protocol.Object{"sessionId": sessionID, "workspaceCount": count}
	if len(paths) > 0 {
		details["workspaces"] = paths
	}
	return operational(CodeSharedByWorkspaces,
		"The session is attached to multiple workspaces", details).
		WithHints(protocol.Hint{
			Code:    "SESSION_KILL_FORCE",
			Kind:    protocol.HintNextStep,
			Message: "Re-run with --force to permanently delete the session for every workspace.",
			Command: protocol.HintCommandOrNil([]string{"session", "kill"}, sessionID, "--force"),
		})
}

// stepStrings 把批次枚举投影成字符串切片。
func stepStrings(steps []killstore.Step) []string {
	result := make([]string, 0, len(steps))
	for _, step := range steps {
		result = append(result, string(step))
	}
	return result
}

// stepPtr 返回 Step 的指针副本。
func stepPtr(step killstore.Step) *killstore.Step {
	copied := step
	return &copied
}
