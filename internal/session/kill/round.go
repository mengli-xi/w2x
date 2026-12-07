package kill

import (
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage/lock"
)

// 本文件实现 kill 对 Session `activeRound` 指针的处理。
//
// 契约固定（session-command-group §3.1/§6）：kill 不因 active Round 而拒绝，但也不能声称 Round
// 正常完成。它只做两件事：
//   - durable `completing` 已经取得 normal terminal fence：先按其 fence 完成终态并清指针，再继续 kill，
//     且不报告 aborted；
//   - registering/active/aborting：在不可逆 kill commit 里一并 fence 成 `aborting`（abortOwner 为本次
//     kill operation），随后写 terminal `aborted`/`termination.cause: session-kill` 并清指针。
//
// 终态账本由 config store 按完整 v2 字段写入（identity、sequence、起始 revision、终态、cleanup），
// 因此 `record rounds`/`record status` 能直接读出 kill 写出的历史。

// settleCompletingRound 在 kill 的准入证明之前完成 durable `completing` 的 normal terminal。
//
// 顺序与 normal stop 的固定恢复序列一致：先写 Round 终态账本并确认计数器，再清 Session 指针。指针最后清除，因此
// 中途崩溃后同一次 kill 会看到同一个 completing fence 并继续，而不是把已完成的 Round 再 abort 一次。
// 非 completing 的 Round 原样返回：它们只能在 commit 中被 fence。
func (u *UseCase) settleCompletingRound(state session.State, handle *lock.Handle) (session.State, error) {
	running, ok := state.(*session.RunningState)
	if !ok || running.ActiveRound == nil || running.ActiveRound.Phase != session.RoundPhaseCompleting {
		return state, nil
	}
	round := running.ActiveRound
	// 账本时间取 completing fence 的 durable 时间：它是重试时唯一不变的锚点。若改用“当前时钟”，
	// 一次“账本已写、指针 CAS 失败”的崩溃会让下一次重试算出不同字节，从而与已有终态冲突并永久卡住。
	at := running.UpdatedAt
	finalRevision, err := u.recordRulesRevision(running.ID, round.RecordName)
	if err != nil {
		return nil, err
	}
	if _, err := u.publishRoundTerminal(handle, store.RoundTerminalInput{
		SessionID:                running.ID,
		RecordName:               round.RecordName,
		RoundID:                  round.RoundID,
		Status:                   store.RoundTerminalStopped,
		Cause:                    store.RoundTerminationStop,
		At:                       at,
		FinalRecordRulesRevision: finalRevision,
		Cleanup:                  store.RoundCleanupDiscarded,
	}); err != nil {
		// 终态账本没写成时不能继续 kill：否则 kill 会删掉唯一能解释这条 Round 的证据。
		return nil, err
	}
	meta := running.Meta
	meta.Revision = running.Revision + 1
	meta.UpdatedAt = u.nextStamp(running.UpdatedAt)
	cleared := &session.RunningState{
		Meta:           meta,
		Status:         session.StatusRunning,
		Storage:        running.Storage,
		CurrentRun:     running.CurrentRun,
		CreationCommit: running.CreationCommit,
		ActiveRound:    nil,
		FailureAudit:   running.FailureAudit,
	}
	if err := u.deps.Repository.CompareAndSwapState(handle, running.Revision, cleared); err != nil {
		return nil, err
	}
	return cleared, nil
}

// finalizeAbortingRound 在 killing commit 之后写 Round 终态并清空 killing 快照。
//
// commit 已经不可逆，因此这里只做幂等收敛：`round.json` 采用 create-if-absent + 内容比较，重复执行只
// 得到 changed=false；指针清除是独立 CAS，crash 后同一次 kill 会从 killing 快照继续。
func (u *UseCase) finalizeAbortingRound(
	killing *session.KillingState,
	handle *lock.Handle,
) (*session.KillingState, error) {
	round := killing.Operation.ActiveRound
	if round == nil {
		return killing, nil
	}
	// 同上：账本时间取 kill commit 的 durable 时间，保证重试写出完全相同的字节。
	at := killing.UpdatedAt
	finalRevision, err := u.recordRulesRevision(killing.ID, round.RecordName)
	if err != nil {
		return nil, err
	}
	if _, err := u.publishRoundTerminal(handle, store.RoundTerminalInput{
		SessionID:                killing.ID,
		RecordName:               round.RecordName,
		RoundID:                  round.RoundID,
		Status:                   store.RoundTerminalAborted,
		Cause:                    store.RoundTerminationSessionKill,
		At:                       at,
		FinalRecordRulesRevision: finalRevision,
		Cleanup:                  store.RoundCleanupDiscarded,
	}); err != nil {
		return nil, err
	}
	meta := killing.Meta
	meta.Revision = killing.Revision + 1
	meta.UpdatedAt = u.nextStamp(killing.UpdatedAt)
	cleared := &session.KillingState{
		Meta:   meta,
		Status: session.StatusKilling,
		Operation: session.KillOperation{
			Kind:        killing.Operation.Kind,
			OperationID: killing.Operation.OperationID,
			ReceiptID:   killing.Operation.ReceiptID,
			Stage:       killing.Operation.Stage,
			Target:      killing.Operation.Target,
			ActiveRound: nil,
			Resources:   killing.Operation.Resources,
		},
		Residuals:    killing.Residuals,
		FailureAudit: killing.FailureAudit,
	}
	if err := u.deps.Repository.CompareAndSwapState(handle, killing.Revision, cleared); err != nil {
		return nil, err
	}
	return cleared, nil
}

// publishRoundTerminal 沿用已提交且符合 fence 分类的终态，再幂等补齐 Record 计数器。
//
// stop/abort 可能已发布账本，却尚未清指针；kill 不能把 verified 或 user-abort 改算成自己的结论。
// stopped/aborted 与当前 fence 相反时仍交给 store 的严格终态比较报冲突，不放宽历史校验。
func (u *UseCase) publishRoundTerminal(handle *lock.Handle, input store.RoundTerminalInput) (store.RoundTerminalResult, error) {
	ledger, err := u.deps.Rounds.ReadRound(input.SessionID, input.RecordName, input.RoundID)
	if err != nil {
		return store.RoundTerminalResult{}, err
	}
	if ledger != nil && ledger.Status.Terminal() && ledger.Status == input.Status.RoundStatus() {
		input = ledger.TerminalInput()
	}
	return u.deps.Rounds.PublishRoundTerminal(handle, input)
}

// activeRoundOf 取出该 state 上唯一的 open Round 指针；其他 lifecycle 返回 nil。
func activeRoundOf(state session.State) *session.ActiveRound {
	running, ok := state.(*session.RunningState)
	if !ok {
		return nil
	}
	return running.ActiveRound
}

// abortedRoundIDs 投影本次 commit 会 fence 的 Round ID。
//
// 只有 running + open Round 才会被 abort：其他 lifecycle 不携带指针，因此返回空列表而不是猜一个。
func abortedRoundIDs(state session.State) []string {
	running, ok := state.(*session.RunningState)
	if !ok || running.ActiveRound == nil {
		return []string{}
	}
	return []string{running.ActiveRound.RoundID}
}

// abortedRoundWarning 构造 `SESSION_ACTIVE_ROUND_ABORTED` warning。
//
// details 只带 safe round ID：routing generation、Record 定义与 checkpoint 都不是公开事实。
func abortedRoundWarning(roundIDs []string) []protocol.Warning {
	if len(roundIDs) == 0 {
		return nil
	}
	details := protocol.Object{"roundId": roundIDs[0]}
	if len(roundIDs) > 1 {
		details["roundIds"] = append([]string{}, roundIDs...)
	}
	return []protocol.Warning{{
		Code:    WarningActiveRoundAborted,
		Message: "An active recording round was fenced and aborted by the permanent session kill.",
		Details: details,
	}}
}

// recordRulesRevision 读取 Record HEAD 的 desired rules revision。
//
// Record 定义缺失时返回 0：终态写入会按“没有 Record 子树”跳过，不会伪造一条历史；这里只是把
// 账本字段填成可校验的零值。
func (u *UseCase) recordRulesRevision(sessionID, recordName string) (int, error) {
	current, err := u.deps.Rounds.ReadRecordCurrent(sessionID, recordName)
	if err != nil {
		return 0, err
	}
	if current == nil {
		return 0, nil
	}
	return current.Head.Desired.RulesRevision, nil
}

// nextStamp 返回不早于 previous 的 canonical 时间戳。
//
// state 迁移要求 updatedAt 不回退；注入时钟在测试里可能落后于已发布 revision，因此这里显式取较大值，
// 而不是让一次合法的 Round 收敛因为时间比较被拒绝。
func (u *UseCase) nextStamp(previous string) string {
	stamp := session.FormatTimestamp(u.deps.Clock.Now())
	if stamp < previous {
		return previous
	}
	return stamp
}
