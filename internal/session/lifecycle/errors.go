package lifecycle

import (
	"strconv"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage/lock"
)

// start/stop 新增或复用的稳定错误码。
//
// 已存在于 session/provision/lock 的 code 直接引用那些包的常量：Agent 不应因为同一个事实来自不同
// 命令而看到不同的机器可读码。
const (
	// CodeBusy 表示目标正处于另一个 lifecycle 过渡中，当前命令不代为收敛。
	CodeBusy = "SESSION_BUSY"
	// CodeCreationInProgress 表示目标仍是 initial `session new` 的 creating 状态。
	CodeCreationInProgress = session.CodeCreationInProgress
	// CodeCreationCommitPending 表示 initial `session new` 的收尾提交尚未完成。
	CodeCreationCommitPending = "SESSION_CREATION_COMMIT_PENDING"
	// CodeNewRecoveryRequired 表示创建中断留下的 needs-recovery 必须由同名 `session new` 收敛。
	CodeNewRecoveryRequired = "SESSION_NEW_RECOVERY_REQUIRED"
	// CodeNeedsRecovery 表示存在需要其他命令收敛的残留（例如中断的 start）。
	CodeNeedsRecovery = "SESSION_NEEDS_RECOVERY"
	// CodeKillInProgress 表示目标正在 permanent kill 流程中。
	CodeKillInProgress = session.CodeKillInProgress
	// CodeActiveRound 表示存在 open Round，stop 必须先由 `record stop`/`record abort` 收敛它。
	CodeActiveRound = session.CodeActiveRound
	// CodeOwnershipUnproven 表示无法证明端口/进程属于本次 Session，因此不 signal。
	CodeOwnershipUnproven = "SESSION_OWNERSHIP_UNPROVEN"
	// CodeStopIncomplete 表示 stop 已开始但无法证明清理完成，状态进入 needs-recovery。
	CodeStopIncomplete = "SESSION_STOP_INCOMPLETE"
	// CodeStartFailed 表示重启失败（清理完整时状态已回到 stopped）。
	CodeStartFailed = "SESSION_START_FAILED"
	// CodeStartRollbackIncomplete 表示重启失败且回滚不完整，状态进入 needs-recovery/origin:start。
	CodeStartRollbackIncomplete = "SESSION_START_ROLLBACK_INCOMPLETE"
	// CodeStartRecoveryIncomplete 表示无法把中断的 start 收敛到 stopped。
	CodeStartRecoveryIncomplete = "SESSION_START_RECOVERY_INCOMPLETE"
	// CodeRunningUnhealthy 表示 running 状态未通过 ensure-running 的健康探测。
	CodeRunningUnhealthy = "SESSION_RUNNING_UNHEALTHY"
	// CodePortChangeRequiresStop 表示 running 时不能用 start 换端口。
	CodePortChangeRequiresStop = "SESSION_PORT_CHANGE_REQUIRES_STOP"
	// CodeRebuildRulesRequiresStopped 表示 `--rebuild-rules` 只对 stopped Session 生效。
	CodeRebuildRulesRequiresStopped = "SESSION_REBUILD_RULES_REQUIRES_STOPPED"
	// CodeStorageRootUnavailable 表示当前 Whistle data root 与 state 冻结值不一致。
	CodeStorageRootUnavailable = "WHISTLE_STORAGE_ROOT_UNAVAILABLE"
	// CodePortInvalid 表示显式 port 不是 1..65535 的十进制整数。
	CodePortInvalid = "SESSION_PORT_INVALID"
	// CodeLockReleaseFailed 与 lock 包的释放失败码一致。
	CodeLockReleaseFailed = lock.CodeReleaseFailed
	// CodeCancelled 与框架的取消错误码一致。
	CodeCancelled = protocol.CodeCancelled

	// 以下 code 由 provision 定义，start 直接复用。
	//
	// CodePortInUse 表示显式端口已被占用。
	CodePortInUse = provision.CodePortInUse
	// CodePortProbeFailed 表示端口探测本身失败。
	CodePortProbeFailed = provision.CodePortProbeFailed
	// CodePortAllocationFailed 表示自动端口在预算内无法使用。
	CodePortAllocationFailed = provision.CodePortAllocationFailed
	// CodeStartTimeout 表示启动预算耗尽。
	CodeStartTimeout = provision.CodeStartTimeout
	// CodeAPIIncompatible 表示 control API 不兼容。
	CodeAPIIncompatible = provision.CodeAPIIncompatible
)

// 成功路径 warning 的稳定 code。
const (
	// WarningProcessAlreadyGone 表示记录的进程已消失，因此 stop 没有发送 signal。
	WarningProcessAlreadyGone = "SESSION_PROCESS_ALREADY_GONE"
	// WarningPortReused 表示旧端口已被另一个实例占用（旧 incarnation 确实消失）。
	WarningPortReused = "SESSION_PORT_REUSED"
	// WarningPortChanged 表示重启时上次端口不可用，已自动换端口。
	WarningPortChanged = "SESSION_PORT_CHANGED"
	// WarningLifecycleRecovered 表示本次调用收敛了上一次中断的 lifecycle 操作。
	WarningLifecycleRecovered = "SESSION_LIFECYCLE_RECOVERED"
	// WarningInstallationChanged 表示重启使用了与上次不同的 Whistle 安装。
	WarningInstallationChanged = "SESSION_WHISTLE_INSTALLATION_CHANGED"
	// WarningTempConfigRetained 表示 running 已发布，但 generated config 未能删除。
	WarningTempConfigRetained = "SESSION_TEMP_CONFIG_RETAINED"
	// WarningAttachmentRecovered 表示本次调用先收敛了一条 pending attachment 事务。
	WarningAttachmentRecovered = "SESSION_ATTACHMENT_RECOVERED"
)

// stopAdmissionError 把“stop 不负责收敛”的 lifecycle 映射成稳定错误。
//
// 契约 §8 的 stop 语义（created/starting/origin 不匹配时）在这里被显式收紧为 busy/in-progress：
// 中断的 start 必须由 `session start` 自己的回滚收敛，`stop` 不猜一个候选的归属；否则 stop 会在
// 没有 start 证据的情况下删除/停止一个它没有完整证明的 candidate。
func stopAdmissionError(state session.State) error {
	meta := state.Identity()
	base := protocol.Object{
		"sessionId":          meta.ID,
		"lifecycle":          string(state.Lifecycle()),
		"resultingLifecycle": string(state.Lifecycle()),
		"recoveryRequired":   state.Lifecycle() == session.StatusNeedsRecovery,
	}
	switch state.(type) {
	case *session.CreatingState:
		return operational(CodeCreationInProgress,
			"Session creation is still in progress", base).WithHints(newSessionHint(meta.Name))
	case *session.RecoveringNewState:
		return operational(CodeNewRecoveryRequired,
			"Session creation left residual resources that require `session new`", base).
			WithHints(newSessionHint(meta.Name))
	case *session.StartingState:
		return operational(CodeBusy,
			"Session start is still in progress; run `session start` again to converge it", base).
			WithHints(startSessionHint(meta.ID))
	case *session.RecoveringStartState:
		return operational(CodeNeedsRecovery,
			"An interrupted start must be converged by `session start` before stopping", base).
			WithHints(startSessionHint(meta.ID))
	case *session.KillingState:
		return operational(CodeKillInProgress, "Session kill is in progress", base)
	default:
		return operational(CodeBusy, "Session lifecycle does not allow stop", base)
	}
}

// startAdmissionError 把“start 不负责收敛”的 lifecycle 映射成稳定错误。
func startAdmissionError(state session.State) error {
	meta := state.Identity()
	base := protocol.Object{
		"sessionId":          meta.ID,
		"lifecycle":          string(state.Lifecycle()),
		"resultingLifecycle": string(state.Lifecycle()),
		"recoveryRequired":   state.Lifecycle() == session.StatusNeedsRecovery,
	}
	switch state.(type) {
	case *session.CreatingState:
		return operational(CodeCreationInProgress,
			"Session creation is still in progress", base).WithHints(newSessionHint(meta.Name))
	case *session.RecoveringNewState:
		return operational(CodeNewRecoveryRequired,
			"Session creation left residual resources that require `session new`", base).
			WithHints(newSessionHint(meta.Name))
	case *session.KillingState:
		return operational(CodeKillInProgress, "Session kill is in progress", base)
	default:
		return operational(CodeBusy, "Session lifecycle does not allow start", base)
	}
}

// activeRoundBlockedError 构造“存在 open Round”的 stop 准入门。
//
// details 只公开 safe round ID、Record name 与 phase：routing generation、checkpoint 与所有权证据
// 属于内部事实。hint 现在引用已实现的 `record stop <record>`：命令落地后，唯一正确的下一步就是收敛
// 这一轮，而不是让 Agent 在 stop 上反复重试。
func activeRoundBlockedError(state *session.RunningState) error {
	round := state.ActiveRound
	details := protocol.Object{
		"sessionId":          state.ID,
		"resultingLifecycle": string(session.StatusRunning),
		"recoveryRequired":   false,
		"roundId":            round.RoundID,
		"recordName":         round.RecordName,
		"roundPhase":         string(round.Phase),
	}
	return operational(CodeActiveRound,
		"An active recording round must finish before stopping the session", details).
		WithHints(protocol.Hint{
			Code:    session.HintFinishActiveRound,
			Kind:    protocol.HintRecovery,
			Message: "Finish or abort the active recording round before stopping this session.",
			Command: protocol.HintCommandOrNil([]string{"record", "stop"}, round.RecordName),
		})
}

// creationCommitPendingError 表示 initial `session.new` 的收尾提交仍然存在。
func creationCommitPendingError(state session.State) error {
	meta := state.Identity()
	return operational(CodeCreationCommitPending,
		"Initial session creation commit must be finalized first",
		protocol.Object{
			"sessionId":          meta.ID,
			"lifecycle":          string(state.Lifecycle()),
			"resultingLifecycle": string(state.Lifecycle()),
			"recoveryRequired":   false,
		}).WithHints(newSessionHint(meta.Name))
}

// ownershipUnprovenError 表示无法证明进程/端口归属，因此没有发送任何 signal。
func ownershipUnprovenError(sessionID, reasonCode string) *protocol.Error {
	details := protocol.Object{
		"sessionId":          sessionID,
		"resultingLifecycle": string(session.StatusRunning),
		"recoveryRequired":   false,
	}
	if reasonCode != "" {
		details["reasonCode"] = reasonCode
	}
	return operational(CodeOwnershipUnproven,
		"Whistle ownership could not be proven; nothing was signalled", details)
}

// newSessionHint 指向同名 `session new`（唯一能收敛 initial creation 的命令）。
//
// 只有 `session new` 的公开语法接受 name，因此这里用 name 而不是 UUID。
func newSessionHint(name string) protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_RETRY_NEW",
		Kind:    protocol.HintRecovery,
		Message: "Run `session new` with the same name to converge the interrupted creation.",
		Command: protocol.HintCommandOrNil([]string{"session", "new"}, name),
	}
}

// startSessionHint 指向 `session start <uuid>`：它会把中断的 candidate 回滚到 stopped 并重新启动。
func startSessionHint(sessionID string) protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_RETRY_START",
		Kind:    protocol.HintRecovery,
		Message: "Run `session start` for this session to converge the interrupted start.",
		Command: protocol.HintCommandOrNil([]string{"session", "start"}, sessionID),
	}
}

// stopSessionHint 指向 `session stop <uuid>`（用于 start 失败后需要先停止再换端口等场景）。
func stopSessionHint(sessionID string) protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_STOP_FIRST",
		Kind:    protocol.HintNextStep,
		Message: "Stop the session before restarting it with a different port.",
		Command: protocol.HintCommandOrNil([]string{"session", "stop"}, sessionID),
	}
}

// startAgainHint 指向带显式端口的 `session start <uuid> --port <port>`。
func startAgainHint(sessionID string, port int) protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_START_WITH_PORT",
		Kind:    protocol.HintNextStep,
		Message: "Start the stopped session with the requested port.",
		Command: protocol.HintCommandOrNil([]string{"session", "start"}, sessionID, "--port", strconv.Itoa(port)),
	}
}
