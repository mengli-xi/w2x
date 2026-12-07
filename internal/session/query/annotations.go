package query

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/status"
)

// item 注解：query 的 warning/hint 只放在对应 item 里，不复制到 outer envelope。
//
// 这样多个 Session 的结论不会互相污染：一个 Session 的 drift 不能变成 list 的整体失败或整体警告。

// item 级注解 code。
const (
	// CodeStateChangedDuringQuery 表示探测期间 durable state 换了 generation。
	CodeStateChangedDuringQuery = "SESSION_STATE_CHANGED_DURING_QUERY"
	// CodeOperationInProgress 表示 lifecycle 操作正在进行。
	CodeOperationInProgress = "SESSION_OPERATION_IN_PROGRESS"
	// CodeNeedsRecovery 表示需要 lifecycle 恢复。
	CodeNeedsRecovery = "SESSION_NEEDS_RECOVERY"
	// CodeControlUnreachable 表示 control API 不可达。
	CodeControlUnreachable = "SESSION_CONTROL_UNREACHABLE"
	// CodeProbeTimeout 表示健康探测超时。
	CodeProbeTimeout = "SESSION_PROBE_TIMEOUT"
	// CodeIdentityMismatch 表示实例身份与 durable state 不符。
	CodeIdentityMismatch = "SESSION_IDENTITY_MISMATCH"
	// CodeDriftDetected 表示检测到 runtime 漂移。
	CodeDriftDetected = "SESSION_DRIFT_DETECTED"
	// CodeAttachmentLimitExceeded 表示 attachment 数量超过正常上限。
	CodeAttachmentLimitExceeded = "SESSION_ATTACHMENT_LIMIT_EXCEEDED"
	// CodeItemWarningsTruncated 表示 item warnings 超过上限而被截断。
	CodeItemWarningsTruncated = "SESSION_ITEM_WARNINGS_TRUNCATED"
	// CodeItemHintsTruncated 表示 item hints 超过上限而被截断。
	CodeItemHintsTruncated = "SESSION_ITEM_HINTS_TRUNCATED"
	// CodeCreateFirst 表示没有任何 Session，建议先创建。
	CodeCreateFirst = "SESSION_CREATE_FIRST"
	// CodeAutoAttachPending 表示 initial `session new` 的 attachment 收尾尚未完成。
	CodeAutoAttachPending = "SESSION_AUTO_ATTACH_PENDING"
	// CodeAttachmentRecoveryRequired 表示 attachment 事务未收敛，只读查询无法证明绑定一致。
	CodeAttachmentRecoveryRequired = "SESSION_ATTACHMENT_RECOVERY_REQUIRED"
	// CodeActiveRound 表示该 Session 上有一个 open Round，因此 stop 会被拒绝。
	CodeActiveRound = session.CodeActiveRound
)

// hint code。
const (
	// CodeStart 指向 `session start <uuid>`。
	CodeStart = "SESSION_START"
	// CodeRetryStatus 指向重新执行 `session status <uuid>`。
	CodeRetryStatus = "SESSION_RETRY_STATUS"
	// CodeInspect 指向 `session status <uuid>` 以查看细节。
	CodeInspect = "SESSION_INSPECT"
	// CodeDriftStop 指向先 stop 再 start 的两条恢复命令之一。
	CodeDriftStop = "SESSION_DRIFT_STOP"
	// CodeDriftStart 指向先 stop 再 start 的两条恢复命令之一。
	CodeDriftStart = "SESSION_DRIFT_START"
	// CodeAwaitTransition 提示过渡状态稍后重查。
	CodeAwaitTransition = "SESSION_AWAIT_TRANSITION"
	// CodeRecoveryNeeded 是 needs-recovery 的纯诊断说明。
	CodeRecoveryNeeded = "SESSION_RECOVERY_NEEDED"
	// CodeRetryNew 指向同名 `session new`，用于收敛 initial creation 的收尾。
	CodeRetryNew = "SESSION_RETRY_NEW"
	// CodeFinishRound 提示先收敛 open Round（带 `record stop <record>` 的可执行 argv）。
	CodeFinishRound = session.HintFinishActiveRound
)

// item 注解上限：warnings 8 条、hints 4 条。
//
// 超限时保留前 N-1 条并追加同类别截断标记，details 给出真实丢弃数量；不能静默截断，否则 Agent 会
// 把不完整的列表当成全部事实。
const (
	maxItemWarnings = 8
	maxItemHints    = 4
)

// annotations 生成一个 item 的 warnings/hints。
//
// 顺序固定为 lifecycle → health → attachment → 诊断，保证同一个故障在不同命令、不同顺序下输出稳定。
func annotations(state session.State, health any, command string, stateChanged bool) ([]protocol.Warning, []protocol.Hint) {
	warnings := make([]protocol.Warning, 0, maxItemWarnings)
	hints := make([]protocol.Hint, 0, maxItemHints)
	identifier := state.Identity()
	sessionID := identifier.ID
	lifecycle := state.Lifecycle()

	if stateChanged {
		warnings = append(warnings, protocol.Warning{
			Code:    CodeStateChangedDuringQuery,
			Message: "Session state changed while probing; stale observations were discarded.",
		})
	}
	switch lifecycle {
	case session.StatusCreating, session.StatusStarting, session.StatusStopping, session.StatusKilling:
		warnings = append(warnings, protocol.Warning{
			Code:    CodeOperationInProgress,
			Message: "A session lifecycle operation is in progress.",
			Details: protocol.Object{"lifecycle": string(lifecycle)},
		})
		hints = append(hints, protocol.Hint{
			Code:    CodeAwaitTransition,
			Kind:    protocol.HintDiagnostic,
			Message: "Wait for this lifecycle operation to finish, then query the session again.",
		})
	case session.StatusNeedsRecovery:
		warnings = append(warnings, protocol.Warning{
			Code:    CodeNeedsRecovery,
			Message: "Session lifecycle recovery is required.",
		})
		hints = append(hints, protocol.Hint{
			Code:    CodeRecoveryNeeded,
			Kind:    protocol.HintDiagnostic,
			Message: "This session needs recovery; run the lifecycle command whose operation was interrupted.",
		})
	}

	if round := activeRoundOf(state); round != nil {
		// open Round 存在时 Session stop 会被拒绝，因此这是一个必须公开的 durable 事实；hint 给出已实现的
		// 精确收敛入口 `record stop <record>`。
		warnings = append(warnings, protocol.Warning{
			Code:    CodeActiveRound,
			Message: "A recording round is open on this session.",
			Details: protocol.Object{
				"roundId": round.RoundID, "recordName": round.RecordName, "phase": string(round.Phase),
			},
		})
		hints = append(hints, protocol.Hint{
			Code:    CodeFinishRound,
			Kind:    protocol.HintNextStep,
			Message: "Finish or abort the open recording round before stopping this session.",
			Command: protocol.HintCommandOrNil([]string{"record", "stop"}, round.RecordName),
		})
	}

	switch status.HealthStatus(health) {
	case "unreachable":
		warnings = append(warnings, protocol.Warning{
			Code:    CodeControlUnreachable,
			Message: "Whistle control API is unreachable.",
		})
		hints = append(hints, healthHint(command, sessionID, CodeRetryStatus, CodeInspect, protocol.HintRecovery))
	case "timeout":
		warnings = append(warnings, protocol.Warning{
			Code:    CodeProbeTimeout,
			Message: "Whistle health probe timed out.",
		})
		hints = append(hints, healthHint(command, sessionID, CodeRetryStatus, CodeInspect, protocol.HintRecovery))
	case "identity-mismatch":
		warnings = append(warnings, protocol.Warning{
			Code:    CodeIdentityMismatch,
			Message: "Whistle instance identity does not match the durable session state.",
		})
	case "drifted":
		drifts := status.DriftsOf(health)
		codes := make([]any, 0, len(drifts))
		for _, drift := range drifts {
			codes = append(codes, drift.Code)
		}
		warnings = append(warnings, protocol.Warning{
			Code:    CodeDriftDetected,
			Message: "Whistle runtime drift was detected.",
			Details: protocol.Object{"driftCodes": codes},
		})
		if command == listCommand {
			hints = append(hints, healthHint(command, sessionID, CodeRetryStatus, CodeInspect, protocol.HintNextStep))
		} else if restartRecoverable(drifts) {
			// 只有“重启能重建的能力漂移”才给可执行恢复动作；身份、metadata、LAN 漂移不猜命令。
			hints = append(hints,
				sessionHint(CodeDriftStop, protocol.HintRecovery,
					"Stop the session, then start it again to rebuild the runtime capabilities.",
					[]string{"session", "stop"}, sessionID),
				sessionHint(CodeDriftStart, protocol.HintNextStep,
					"Start the session again after the stop completes.",
					[]string{"session", "start"}, sessionID),
			)
		}
	}

	if running, ok := state.(*session.RunningState); ok && running.CreationCommit != nil {
		// initial `session new` 的 attachment/name/marker 收尾尚未完成：Agent 必须先收敛它，否则
		// 普通 attach/detach/start/stop 都会被 marker 阻断。
		warnings = append(warnings, protocol.Warning{
			Code:    CodeAutoAttachPending,
			Message: "Initial workspace attachment is pending.",
			Details: protocol.Object{"phase": running.CreationCommit.Phase},
		})
		hint := protocol.Hint{
			Code:    CodeRetryNew,
			Kind:    protocol.HintRecovery,
			Message: "Run `session new` with the same name to converge the interrupted creation.",
		}
		if argv, err := protocol.ApplicationArgv([]string{"session", "new"}, identifier.Name); err == nil {
			hint.Command = &protocol.HintCommand{Argv: argv}
		}
		hints = append(hints, hint)
	}
	if attachment, ok := attachmentsOf(state); ok && attachment.Status == "limit-exceeded" {
		warnings = append(warnings, protocol.Warning{
			Code:    CodeAttachmentLimitExceeded,
			Message: "Session attachment count exceeds the normal limit.",
			Details: protocol.Object{"count": attachment.Count},
		})
	}
	if lifecycle == session.StatusStopped {
		hints = append(hints, sessionHint(CodeStart, protocol.HintNextStep,
			"Start the session again; the stopped session keeps its storage and configuration intent.",
			[]string{"session", "start"}, sessionID))
	}
	return capWarnings(warnings), capHints(hints)
}

// activeRoundOf 取出该 state 上唯一的 open Round 指针；没有（或 lifecycle 不携带）时为 nil。
func activeRoundOf(state session.State) *session.ActiveRound {
	running, ok := state.(*session.RunningState)
	if !ok {
		return nil
	}
	return running.ActiveRound
}

// attachmentsOf 取出 durable 状态里的 attachment 投影（用于 item 注解）。
func attachmentsOf(state session.State) (status.AttachmentsLimitExceeded, bool) {
	switch typed := state.(type) {
	case *session.CreatingState:
		return attachmentLimit(typed.Identity())
	case *session.StartingState:
		return attachmentLimit(typed.Identity())
	case *session.RunningState:
		return attachmentLimit(typed.Identity())
	case *session.StoppingState:
		return attachmentLimit(typed.Identity())
	case *session.StoppedState:
		return attachmentLimit(typed.Identity())
	case *session.KillingState:
		return attachmentLimit(typed.Identity())
	case *session.RecoveringNewState:
		return attachmentLimit(typed.Identity())
	case *session.RecoveringStartState:
		return attachmentLimit(typed.Identity())
	case *session.RecoveringStopState:
		return attachmentLimit(typed.Identity())
	default:
		return status.AttachmentsLimitExceeded{}, false
	}
}

// attachmentLimit 判断该 Session 的 attachment 数量是否超过正常上限。
func attachmentLimit(meta *session.Meta) (status.AttachmentsLimitExceeded, bool) {
	if len(meta.Attachments) <= session.MaxAttachments {
		return status.AttachmentsLimitExceeded{}, false
	}
	return status.AttachmentsLimitExceeded{Status: "limit-exceeded", Count: len(meta.Attachments)}, true
}

// restartRecoverable 判断这批 drift 是否只包含“重新 start 就能重建”的能力事实。
func restartRecoverable(drifts []status.Drift) bool {
	if len(drifts) == 0 {
		return false
	}
	for _, drift := range drifts {
		switch drift.Code {
		case status.DriftHTTPSCaptureDisabled, status.DriftMultipleChoiceDisabled,
			status.DriftRulesDisabled, status.DriftMultiEnvEnabled, status.DriftPluginPolicyMismatch:
			continue
		default:
			return false
		}
	}
	return true
}

// healthHint 为 status/list 选择对应的可执行重查建议。
func healthHint(command, sessionID, statusCode, listCode string, kind protocol.HintKind) protocol.Hint {
	code := statusCode
	message := "Run the status query again to retry the health probe."
	if command == listCommand {
		code = listCode
		message = "Inspect this session with a full status query."
	}
	return sessionHint(code, kind, message, []string{"session", "status"}, sessionID)
}

// sessionHint 由已注册命令路径与 UUID 构造可执行 hint。
//
// argv 只来自固定路径常量与不可变 UUID；不使用字符串拼接，也不引用尚未注册的命令。构造失败时降级
// 为不含 command 的说明（保留 code/message），绝不输出半截 argv。
func sessionHint(code string, kind protocol.HintKind, message string, path []string, sessionID string) protocol.Hint {
	hint := protocol.Hint{Code: code, Kind: kind, Message: message}
	if argv, err := protocol.ApplicationArgv(path, sessionID); err == nil {
		hint.Command = &protocol.HintCommand{Argv: argv}
	}
	return hint
}

// capWarnings 截断 warnings 并追加标记。
func capWarnings(warnings []protocol.Warning) []protocol.Warning {
	if len(warnings) <= maxItemWarnings {
		return warnings
	}
	capped := append([]protocol.Warning(nil), warnings[:maxItemWarnings-1]...)
	return append(capped, protocol.Warning{
		Code:    CodeItemWarningsTruncated,
		Message: "Additional item warnings were omitted.",
		Details: protocol.Object{"droppedCount": len(warnings) - (maxItemWarnings - 1)},
	})
}

// capHints 截断 hints 并追加标记。
func capHints(hints []protocol.Hint) []protocol.Hint {
	if len(hints) <= maxItemHints {
		return hints
	}
	capped := append([]protocol.Hint(nil), hints[:maxItemHints-1]...)
	return append(capped, protocol.Hint{
		Code:    CodeItemHintsTruncated,
		Kind:    protocol.HintDiagnostic,
		Message: "Additional item hints were omitted.",
	})
}
