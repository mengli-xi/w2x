package definition

import (
	"context"

	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage/lock"
)

// 本文件实现 Record Round 的生命周期：start/stop/abort/rounds、`rules reset --record` 以及
// `record status` 的 Round 投影。
//
// 状态机（ADR 0017 R21–R24、COMMANDS §1.2）：
//
//	idle ──start──> registering ──物化+read-back──> active ──stop──> completing ──> stopped
//	                    │                            │                 │
//	                    └──────────abort─────────────┴─────────────────┴──> aborting ──> aborted
//
// 三个不变量决定了崩溃后的行为：
//   - Session `activeRound` 指针是 start 的本地 commit point，先于任何 Whistle effect；
//   - Record Rule HEAD 的 `activeRound.materialized` 只有在 read-back 通过后才推进；
//   - 终态账本（round.json）与 record.json 计数器先于指针清除写入。
//
// 因此每个阶段崩溃后都能按同一指针继续：registering 重试物化、completing 重试收敛终态、aborting
// 重试清理与终态，不会留下“指针是 active、列表没生效”或反过来的状态。

// RecordStartInput 是 `record start` 的输入。
type RecordStartInput struct {
	// Name 是 Record name 原文。
	Name string
}

// RecordLifecycleInput 是 `record stop`/`record abort` 的输入。
type RecordLifecycleInput struct {
	// Name 是 Record name 原文。
	Name string
}

// RecordRoundsInput 是 `record rounds` 的输入。
type RecordRoundsInput struct {
	// Name 是 Record name 原文。
	Name string
}

// roundGeneration 是本版本固定使用的 routing generation。
//
// w2x 没有 Collector，generation 保留为状态 schema 字段；不存在第二个 Collection 需要换代。
const roundGeneration = 1

// stopCompletionCheckpoint 是 normal stop 的 completion fence 名称。
//
// 它只表示“这一轮已被授权按正常终态收敛”，不表示流量已 drain（Round 不拥有流量）。
const stopCompletionCheckpoint = "record-rules-cleared"

// admitRunning 执行 Round 命令共用的 lifecycle 准入。
//
// 它们只允许 durable `running`（且初始创建已收尾）；其他 lifecycle 返回稳定错误，让 Agent 知道该重试
// 还是先走 lifecycle 收敛。
func admitRunning(state session.State) (*session.RunningState, error) {
	meta := state.Identity()
	switch typed := state.(type) {
	case *session.RunningState:
		if typed.CreationCommit != nil {
			return nil, protocol.NewError(protocol.CategoryOperational, CodeSessionCreationCommitPending,
				"Initial session creation commit must be finalized first",
				protocol.Object{"sessionId": meta.ID})
		}
		return typed, nil
	case *session.CreatingState:
		return nil, protocol.NewError(protocol.CategoryOperational, session.CodeCreationInProgress,
			"Initial session creation is still in progress", protocol.Object{"sessionId": meta.ID})
	case *session.RecoveringNewState:
		return nil, protocol.NewError(protocol.CategoryOperational, CodeSessionNewRecoveryRequired,
			"Initial session creation requires recovery", protocol.Object{"sessionId": meta.ID})
	case *session.KillingState:
		return nil, protocol.NewError(protocol.CategoryOperational, session.CodeKillInProgress,
			"Session kill is in progress", protocol.Object{"sessionId": meta.ID})
	default:
		return nil, sessionRequiresRunningError(meta.ID, lifecycleStatus(state.Lifecycle()),
			"Record Round lifecycle requires a running Session")
	}
}

// StartRound 执行 `record start`。
//
// 顺序固定：lifecycle/health 准入 → 只读物化预检 → 保留 sequence → 写 registering 账本 → 发布
// registering 指针（本地 commit point）→ 物化 Record list 并 read-back → 账本 active → 指针 active。
// 每一步都可重试：指针存在且仍是 registering 时走 resume 分支，不重新分配 sequence。
func (u *UseCase) StartRound(
	ctx context.Context,
	input RecordStartInput,
) (RecordStartData, []protocol.Warning, error) {
	if err := validateRecordName(input.Name); err != nil {
		return RecordStartData{}, nil, err
	}
	var data RecordStartData
	warnings, err := u.withMutation(ctx, lock.OperationRecordMutate, func(ctx context.Context, current *mutation) error {
		running, err := admitRunning(current.state)
		if err != nil {
			return err
		}
		snapshot, err := u.readRecordSnapshot(current.sessionID, input.Name)
		if err != nil {
			return err
		}
		if snapshot == nil {
			return recordNotFoundError(input.Name)
		}
		if running.ActiveRound != nil {
			if running.ActiveRound.RecordName != input.Name {
				return sessionActiveRoundError(running.ActiveRound.RecordName, running.ActiveRound.RoundID)
			}
			if running.ActiveRound.Phase == session.RoundPhaseRegistering {
				// 上一次 start 已提交指针但还没确认物化：继续同一 roundId，不分配新 sequence。
				var resumed RecordStartData
				resumed, err = u.resumeRegistering(ctx, current, running, snapshot)
				if err != nil {
					return err
				}
				data = resumed
				return nil
			}
			return recordAlreadyActiveError(input.Name, running.ActiveRound.RoundID,
				string(running.ActiveRound.Phase))
		}
		if snapshot.Definition.RoundCount >= store.MaxRoundsPerRecord {
			return recordRoundLimitError(input.Name, store.MaxRoundsPerRecord)
		}
		if err := u.deps.Runtime.EnsureHealthy(ctx, running.ID); err != nil {
			return err
		}
		port, err := runningPort(current.state)
		if err != nil {
			return err
		}
		// pre-commit 残留（staging 目录、已保留 sequence 但从未发布指针的账本）在本轮任何新 effect 之前
		// 清理：它们从未生效，留着会让 `record rounds` 看到一条不存在的历史。
		if err := u.deps.Store.CleanupPreCommitRounds(current.lock, current.sessionID, input.Name,
			snapshot.Definition.NextSequence-1); err != nil {
			return err
		}
		recordInput := current.recordMaterializeInput(port, input.Name)
		revisions, err := u.deps.Materializer.PrepareRecordStart(ctx, recordInput)
		if err != nil {
			return err
		}
		sequence := snapshot.Definition.NextSequence
		roundID, err := u.newUUID()
		if err != nil {
			return err
		}
		startedAt := u.now()
		if _, err := u.deps.Store.ReserveRecordRoundSequence(current.lock, current.sessionID,
			input.Name, startedAt); err != nil {
			return err
		}
		if _, err := u.deps.Store.CreateRound(current.lock, store.RoundCreateInput{
			SessionID:                 current.sessionID,
			RecordName:                input.Name,
			RoundID:                   roundID,
			Sequence:                  sequence,
			StartedAt:                 startedAt,
			StartSessionRulesRevision: revisions.SessionRevision,
			StartRecordRulesRevision:  revisions.RecordRevision,
		}); err != nil {
			return err
		}
		startOperationID := current.operationID
		registering := &session.ActiveRound{
			RoundID:          roundID,
			RecordName:       input.Name,
			Generation:       roundGeneration,
			Phase:            session.RoundPhaseRegistering,
			StartOperationID: &startOperationID,
		}
		fenced, err := u.publishActiveRound(current, running, registering)
		if err != nil {
			return err
		}
		if err := u.deps.Materializer.BeginRecordRound(ctx, recordInput, roundID); err != nil {
			return err
		}
		if _, err := u.deps.Store.PublishRoundActive(current.lock, current.sessionID, input.Name,
			roundID); err != nil {
			return err
		}
		active := &session.ActiveRound{
			RoundID: roundID, RecordName: input.Name, Generation: roundGeneration,
			Phase: session.RoundPhaseActive,
		}
		if _, err := u.publishActiveRound(current, fenced, active); err != nil {
			return err
		}
		ledger, err := u.deps.Store.ReadRound(current.sessionID, input.Name, roundID)
		if err != nil || ledger == nil {
			return u.roundLedgerUnavailable(current.sessionID, input.Name, roundID, err)
		}
		phase := session.RoundPhaseActive
		record, err := u.readRecordSummary(current.state, input.Name)
		if err != nil {
			return err
		}
		data = RecordStartData{Ready: true, Record: record, Round: projectRound(*ledger, &phase)}
		return nil
	})
	if err != nil {
		return RecordStartData{}, nil, err
	}
	return data, warnings, nil
}

// resumeRegistering 继续一个已提交但尚未确认物化的 Round。
//
// 它不分配新 sequence、不改写指针的 startOperationId：本次调用的 operationId 只用于锁与 revision。
// 起始 revision 必须与账本一致，否则说明“registration 期间规则被改过”，只能 fail closed 交由 abort。
func (u *UseCase) resumeRegistering(
	ctx context.Context,
	current *mutation,
	running *session.RunningState,
	snapshot *store.RecordSnapshot,
) (RecordStartData, error) {
	pointer := running.ActiveRound
	ledger, err := u.deps.Store.ReadRound(current.sessionID, pointer.RecordName, pointer.RoundID)
	if err != nil {
		return RecordStartData{}, err
	}
	if ledger == nil {
		return RecordStartData{}, roundStateInvalidError(pointer.RecordName, pointer.RoundID,
			string(pointer.Phase), "REGISTERING_ROUND_METADATA_INVALID")
	}
	if ledger.Status.Terminal() || ledger.Sequence != snapshot.Definition.NextSequence-1 {
		return RecordStartData{}, roundStateInvalidError(pointer.RecordName, pointer.RoundID,
			string(pointer.Phase), "REGISTERING_ROUND_METADATA_INVALID")
	}
	if err := u.deps.Runtime.EnsureHealthy(ctx, running.ID); err != nil {
		return RecordStartData{}, err
	}
	port, err := runningPort(current.state)
	if err != nil {
		return RecordStartData{}, err
	}
	recordInput := current.recordMaterializeInput(port, pointer.RecordName)
	// 指针已发布，Record Rule HEAD 的 fence 可能已经是本轮（BeginRecordRound 先写 fence 再写 Whistle）：
	// resume 预检必须接受同一 roundId 的 fence，否则“Whistle 读回超时”的重试就永远无法收敛。
	revisions, err := u.deps.Materializer.ResumeRecordStart(ctx, recordInput, pointer.RoundID)
	if err != nil {
		return RecordStartData{}, err
	}
	if revisions.SessionRevision != ledger.StartSessionRulesRevision ||
		revisions.RecordRevision != ledger.StartRecordRulesRevision {
		return RecordStartData{}, roundStateInvalidError(pointer.RecordName, pointer.RoundID,
			string(pointer.Phase), "REGISTERING_RULE_REVISION_MISMATCH")
	}
	if err := u.deps.Materializer.BeginRecordRound(ctx, recordInput, pointer.RoundID); err != nil {
		return RecordStartData{}, err
	}
	if _, err := u.deps.Store.PublishRoundActive(current.lock, current.sessionID, pointer.RecordName,
		pointer.RoundID); err != nil {
		return RecordStartData{}, err
	}
	active := &session.ActiveRound{
		RoundID: pointer.RoundID, RecordName: pointer.RecordName, Generation: pointer.Generation,
		Phase: session.RoundPhaseActive,
	}
	if _, err := u.publishActiveRound(current, running, active); err != nil {
		return RecordStartData{}, err
	}
	stored, err := u.deps.Store.ReadRound(current.sessionID, pointer.RecordName, pointer.RoundID)
	if err != nil || stored == nil {
		return RecordStartData{}, u.roundLedgerUnavailable(current.sessionID, pointer.RecordName,
			pointer.RoundID, err)
	}
	phase := session.RoundPhaseActive
	record, err := u.readRecordSummary(current.state, pointer.RecordName)
	if err != nil {
		return RecordStartData{}, err
	}
	return RecordStartData{Ready: true, Record: record, Round: projectRound(*stored, &phase)}, nil
}

// StopRound 执行 `record stop`。
//
// 它要求 Session running 且健康（ADR 0017 R23）：Whistle 不可达时返回错误并提示改用 `record abort`。
// 已处于 completing 的 Round 走同一收敛路径（幂等重试），因此崩溃后再次 stop 会收敛到同一终态。
func (u *UseCase) StopRound(
	ctx context.Context,
	input RecordLifecycleInput,
) (RecordRoundLifecycleData, []protocol.Warning, error) {
	if err := validateRecordName(input.Name); err != nil {
		return RecordRoundLifecycleData{}, nil, err
	}
	var data RecordRoundLifecycleData
	warnings, err := u.withMutation(ctx, lock.OperationRecordMutate, func(ctx context.Context, current *mutation) error {
		running, err := admitRunning(current.state)
		if err != nil {
			return err
		}
		pointer := activeRoundForRecord(current.state, input.Name)
		if pointer == nil {
			return recordNotActiveError(input.Name)
		}
		switch pointer.Phase {
		case session.RoundPhaseCompleting:
			var converged RecordRoundLifecycleData
			converged, err = u.finishNormalStop(ctx, current, running)
			if err != nil {
				return err
			}
			data = converged
			return nil
		case session.RoundPhaseRegistering, session.RoundPhaseAborting:
			return roundStateInvalidError(input.Name, pointer.RoundID, string(pointer.Phase),
				"ROUND_PHASE_NOT_STOPPABLE").WithHints(recordAbortHint(input.Name))
		}
		if err := u.deps.Runtime.EnsureHealthy(ctx, running.ID); err != nil {
			return recordStopUnhealthyError(input.Name, err)
		}
		checkpoint := stopCompletionCheckpoint
		completing := &session.ActiveRound{
			RoundID: pointer.RoundID, RecordName: pointer.RecordName, Generation: pointer.Generation,
			Phase: session.RoundPhaseCompleting, CompletionCheckpoint: &checkpoint,
		}
		fenced, err := u.publishActiveRound(current, running, completing)
		if err != nil {
			return err
		}
		converged, err := u.finishNormalStop(ctx, current, fenced)
		if err != nil {
			return err
		}
		data = converged
		return nil
	})
	if err != nil {
		return RecordRoundLifecycleData{}, nil, err
	}
	return data, warnings, nil
}

// finishNormalStop 是 completing fence 之后的固定收敛序列。
//
// 顺序：健康探测 → 撤掉 Record list 并 read-back（verified）→ 写终态 stopped/stop 与计数器 → 清空
// Session 指针。账本时间取 completing 状态的 durable updatedAt：它是重试时唯一不变的锚点，改用当前
// 时钟会让“账本已写、指针 CAS 失败”的重试算出不同字节并与已有终态冲突。
func (u *UseCase) finishNormalStop(
	ctx context.Context,
	current *mutation,
	running *session.RunningState,
) (RecordRoundLifecycleData, error) {
	pointer := running.ActiveRound
	if pointer == nil {
		return RecordRoundLifecycleData{}, roundStateInvalidError("", "", "", "COMPLETING_ROUND_MISSING")
	}
	ledger, err := u.deps.Store.ReadRound(current.sessionID, pointer.RecordName, pointer.RoundID)
	if err != nil {
		return RecordRoundLifecycleData{}, err
	}
	if ledger == nil {
		return RecordRoundLifecycleData{}, u.roundLedgerUnavailable(current.sessionID,
			pointer.RecordName, pointer.RoundID, nil)
	}
	if !ledger.Status.Terminal() {
		if err := u.deps.Runtime.EnsureHealthy(ctx, running.ID); err != nil {
			return RecordRoundLifecycleData{}, recordStopUnhealthyError(pointer.RecordName, err)
		}
		port, err := runningPort(current.state)
		if err != nil {
			return RecordRoundLifecycleData{}, err
		}
		if err := u.deps.Materializer.ClearRecordActive(ctx,
			current.recordMaterializeInput(port, pointer.RecordName)); err != nil {
			return RecordRoundLifecycleData{}, err
		}
		finalRevision, err := u.recordRulesRevision(current.sessionID, pointer.RecordName)
		if err != nil {
			return RecordRoundLifecycleData{}, err
		}
		if _, err := u.deps.Store.PublishRoundTerminal(current.lock, store.RoundTerminalInput{
			SessionID:                current.sessionID,
			RecordName:               pointer.RecordName,
			RoundID:                  pointer.RoundID,
			Status:                   store.RoundTerminalStopped,
			Cause:                    store.RoundTerminationStop,
			At:                       running.UpdatedAt,
			FinalRecordRulesRevision: finalRevision,
			Cleanup:                  store.RoundCleanupVerified,
		}); err != nil {
			return RecordRoundLifecycleData{}, err
		}
		ledger, err = u.deps.Store.ReadRound(current.sessionID, pointer.RecordName, pointer.RoundID)
		if err != nil || ledger == nil {
			return RecordRoundLifecycleData{}, u.roundLedgerUnavailable(current.sessionID,
				pointer.RecordName, pointer.RoundID, err)
		}
	}
	// 终态存在只证明账本已发布；计数器可能尚未写成。清指针前按已提交事实幂等补齐。
	if ledger.Status != store.RoundStatusStopped {
		return RecordRoundLifecycleData{}, roundStateInvalidError(pointer.RecordName, pointer.RoundID,
			string(pointer.Phase), "ROUND_TERMINAL_CONFLICT")
	}
	if _, err := u.deps.Store.PublishRoundTerminal(current.lock, ledger.TerminalInput()); err != nil {
		return RecordRoundLifecycleData{}, err
	}
	if _, err := u.publishActiveRound(current, running, nil); err != nil {
		return RecordRoundLifecycleData{}, err
	}
	return u.lifecycleData(current, pointer.RecordName, *ledger)
}

// AbortRound 执行 `record abort`。
//
// 它是唯一的离线收敛入口（ADR 0017 R23）：Whistle 健康时撤列表并 read-back（verified）；进程被证明
// 消失（missing/reused 且旧 nonce 不再服务）时把清理推迟到下一次 `session start` 并在 Session Rule
// HEAD 上留下 `recordCleanupPending`；unknown 不授权任何本地收敛，直接报错。
func (u *UseCase) AbortRound(
	ctx context.Context,
	input RecordLifecycleInput,
) (RecordRoundLifecycleData, []protocol.Warning, []protocol.Hint, error) {
	if err := validateRecordName(input.Name); err != nil {
		return RecordRoundLifecycleData{}, nil, nil, err
	}
	var data RecordRoundLifecycleData
	hints := []protocol.Hint{}
	warnings, err := u.withMutation(ctx, lock.OperationRecordMutate, func(ctx context.Context, current *mutation) error {
		running, err := admitRunning(current.state)
		if err != nil {
			return err
		}
		snapshot, err := u.readRecordSnapshot(current.sessionID, input.Name)
		if err != nil {
			return err
		}
		if snapshot == nil {
			return recordNotFoundError(input.Name)
		}
		pointer := activeRoundForRecord(current.state, input.Name)
		if pointer == nil {
			return recordNotActiveError(input.Name)
		}
		if pointer.Phase == session.RoundPhaseCompleting {
			// durable completing 已取得 normal terminal fence：abort 不推翻它，按 normal stop 收敛。
			converged, err := u.finishNormalStop(ctx, current, running)
			if err != nil {
				return err
			}
			data = converged
			return nil
		}
		if pointer.Phase != session.RoundPhaseAborting {
			aborting := pointer.Aborting(current.operationID)
			fenced, err := u.publishActiveRound(current, running, &aborting)
			if err != nil {
				return err
			}
			running = fenced
			pointer = fenced.ActiveRound
		}
		ledger, err := u.deps.Store.ReadRound(current.sessionID, input.Name, pointer.RoundID)
		if err != nil {
			return err
		}
		if ledger != nil && ledger.Status.Terminal() {
			converged, err := u.convergeAborted(ctx, current, running, pointer, ledger.Cleanup.RecordRules)
			if err != nil {
				return err
			}
			data = converged
			if ledger.Cleanup.RecordRules == store.RoundCleanupDeferred {
				if hint := sessionStopHint(current.sessionID); hint != nil {
					hints = append(hints, *hint)
				}
			}
			return nil
		}
		port, err := runningPort(current.state)
		if err != nil {
			return err
		}
		recordInput := current.recordMaterializeInput(port, input.Name)
		cleanup := store.RoundCleanupVerified
		if healthErr := u.deps.Runtime.EnsureHealthy(ctx, running.ID); healthErr != nil {
			gone, goneErr := u.deps.Runtime.ProvenGone(ctx, running.CurrentRun)
			if goneErr != nil {
				return roundCleanupUnprovenError(input.Name, pointer.RoundID, "PROCESS_PROBE_FAILED", goneErr)
			}
			if !gone {
				// unknown 不授权离线收敛：进程可能还活着，撤掉 list 的“成功”无法证明。
				return roundCleanupUnprovenError(input.Name, pointer.RoundID, "WHISTLE_UNREACHABLE", healthErr)
			}
			if err := u.deps.Materializer.DeferRecordActiveCleanup(ctx, recordInput); err != nil {
				return err
			}
			cleanup = store.RoundCleanupDeferred
			// 离线收敛后 Session 仍是 durable running，但实例已经不在了：唯一正确的下一步是先 stop
			// 再 start。hint 只引用已实现命令与不可变 UUID。
			if hint := sessionStopHint(current.sessionID); hint != nil {
				hints = append(hints, *hint)
			}
		} else if err := u.deps.Materializer.ClearRecordActive(ctx, recordInput); err != nil {
			return err
		}
		converged, err := u.convergeAborted(ctx, current, running, pointer, cleanup)
		if err != nil {
			return err
		}
		data = converged
		return nil
	})
	if err != nil {
		return RecordRoundLifecycleData{}, nil, nil, err
	}
	return data, warnings, hints, nil
}

// convergeAborted 写入 aborted 终态、计数器并清空指针。
func (u *UseCase) convergeAborted(
	ctx context.Context,
	current *mutation,
	running *session.RunningState,
	pointer *session.ActiveRound,
	cleanup store.RoundCleanupRecordRules,
) (RecordRoundLifecycleData, error) {
	_ = ctx
	ledger, err := u.deps.Store.ReadRound(current.sessionID, pointer.RecordName, pointer.RoundID)
	if err != nil {
		return RecordRoundLifecycleData{}, err
	}
	if ledger == nil {
		return RecordRoundLifecycleData{}, u.roundLedgerUnavailable(current.sessionID,
			pointer.RecordName, pointer.RoundID, nil)
	}
	if !ledger.Status.Terminal() {
		finalRevision, err := u.recordRulesRevision(current.sessionID, pointer.RecordName)
		if err != nil {
			return RecordRoundLifecycleData{}, err
		}
		if _, err := u.deps.Store.PublishRoundTerminal(current.lock, store.RoundTerminalInput{
			SessionID:                current.sessionID,
			RecordName:               pointer.RecordName,
			RoundID:                  pointer.RoundID,
			Status:                   store.RoundTerminalAborted,
			Cause:                    store.RoundTerminationUserAbort,
			At:                       running.UpdatedAt,
			FinalRecordRulesRevision: finalRevision,
			Cleanup:                  cleanup,
		}); err != nil {
			return RecordRoundLifecycleData{}, err
		}
		ledger, err = u.deps.Store.ReadRound(current.sessionID, pointer.RecordName, pointer.RoundID)
		if err != nil || ledger == nil {
			return RecordRoundLifecycleData{}, u.roundLedgerUnavailable(current.sessionID,
				pointer.RecordName, pointer.RoundID, err)
		}
	}
	// 与 normal stop 一样，终态账本不能代替计数器的发布确认。
	if ledger.Status != store.RoundStatusAborted {
		return RecordRoundLifecycleData{}, roundStateInvalidError(pointer.RecordName, pointer.RoundID,
			string(pointer.Phase), "ROUND_TERMINAL_CONFLICT")
	}
	if _, err := u.deps.Store.PublishRoundTerminal(current.lock, ledger.TerminalInput()); err != nil {
		return RecordRoundLifecycleData{}, err
	}
	if _, err := u.publishActiveRound(current, running, nil); err != nil {
		return RecordRoundLifecycleData{}, err
	}
	return u.lifecycleData(current, pointer.RecordName, *ledger)
}

// ListRounds 执行 `record rounds`。
//
// 只读、按 sequence 降序枚举不可变账本；open Round 的 status 取 Session 指针的 phase。它不探测
// Whistle：Round 已经不拥有流量，账本就是全部可交付事实。
func (u *UseCase) ListRounds(
	ctx context.Context,
	input RecordRoundsInput,
) ([]RecordRoundListItem, []protocol.Warning, error) {
	_ = ctx
	if err := validateRecordName(input.Name); err != nil {
		return nil, nil, err
	}
	state, err := u.readTarget()
	if err != nil {
		return nil, nil, err
	}
	if err := admitSession(state); err != nil {
		return nil, nil, err
	}
	sessionID := state.Identity().ID
	if err := u.requireRecordExists(sessionID, input.Name); err != nil {
		return nil, nil, err
	}
	ledgers, err := u.deps.Store.ListRounds(sessionID, input.Name)
	if err != nil {
		return nil, nil, err
	}
	pointer := activeRoundForRecord(state, input.Name)
	items := make([]RecordRoundListItem, 0, len(ledgers))
	for _, ledger := range ledgers {
		var phase *session.RoundPhase
		if pointer != nil && pointer.RoundID == ledger.ID {
			value := pointer.Phase
			phase = &value
		}
		items = append(items, RecordRoundListItem{ItemType: "round", Round: projectRound(ledger, phase)})
	}
	return items, nil, nil
}

// ResetRecordRules 执行 `rules reset --record`。
//
// 只允许目标 Record 当前有 active Round；内容恢复到该轮开始时记录的 `startRecordRulesRevision`
// （不回滚 Values），并作为一条新的单调 revision 立即物化。历史 revision 与 Round 账本都不改写。
func (u *UseCase) ResetRecordRules(
	ctx context.Context,
	input RecordRoundsInput,
) (RulesMutationData, []protocol.Warning, error) {
	if err := validateRecordName(input.Name); err != nil {
		return RulesMutationData{}, nil, err
	}
	var data RulesMutationData
	warnings, err := u.withMutation(ctx, lock.OperationRulesMutate, func(ctx context.Context, current *mutation) error {
		if err := admitSession(current.state); err != nil {
			return err
		}
		if _, ok := current.state.(*session.RunningState); !ok {
			return sessionRequiresRunningError(current.sessionID, lifecycleStatus(current.state.Lifecycle()),
				"`rules reset --record` requires an active Round")
		}
		pointer := activeRoundForRecord(current.state, input.Name)
		if pointer == nil {
			return recordNotActiveError(input.Name)
		}
		if pointer.Phase != session.RoundPhaseActive {
			return activeRoundBusyError(input.Name, "ROUND_NOT_ACTIVE_PHASE")
		}
		ledger, err := u.deps.Store.ReadRound(current.sessionID, input.Name, pointer.RoundID)
		if err != nil {
			return err
		}
		if ledger == nil {
			return u.roundLedgerUnavailable(current.sessionID, input.Name, pointer.RoundID, nil)
		}
		started, err := u.deps.Store.ReadRecordRulesRevision(current.sessionID, input.Name,
			ledger.StartRecordRulesRevision)
		if err != nil {
			return err
		}
		loaded, err := u.loadContent(current.state, input.Name)
		if err != nil {
			return err
		}
		restored, err := rules.Reset(loaded.rules, started, domainLimits())
		if err != nil {
			return err
		}
		started = restored.Set
		if err := validateCandidate(input.Name, started, loaded.values); err != nil {
			return err
		}
		// no-op 只免新 revision，不免运行准入、pending 恢复与 drift 检查。
		if err := u.reconcileRunning(ctx, current, input.Name); err != nil {
			return err
		}
		if !restored.Changed {
			data = RulesMutationData{
				Operation:  string(store.OperationReset),
				Scope:      scopeName(input.Name),
				RecordName: input.Name,
				Changed:    false,
				Revision:   loaded.rulesRevision,
				RuleCount:  len(loaded.rules.Rules),
				Changes:    RuleChanges{},
			}
			return u.finishCleanupObligation(current, loaded)
		}
		restoredFrom := ledger.StartRecordRulesRevision
		port, err := runningPort(current.state)
		if err != nil {
			return err
		}
		result, err := u.deps.Store.AppendRecordRules(current.sessionID, input.Name, started, store.RevisionMeta{
			Operation:            store.OperationReset,
			OperationID:          current.operationID,
			CreatedAt:            u.now(),
			RoundID:              pointer.RoundID,
			RestoredFromRevision: &restoredFrom,
		}, current.lock)
		if err != nil {
			return err
		}
		if result.Changed {
			if err := u.deps.Materializer.MaterializeRecordDesired(ctx,
				current.recordMaterializeInput(port, input.Name)); err != nil {
				return err
			}
		}
		data = RulesMutationData{
			Operation:  string(store.OperationReset),
			Scope:      scopeName(input.Name),
			RecordName: input.Name,
			Changed:    result.Changed,
			Revision:   result.Revision.RulesRevision,
			RuleCount:  len(started.Rules),
			Changes:    RuleChanges{Updated: len(started.Rules)},
		}
		return nil
	})
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	return data, warnings, nil
}

// publishActiveRound 在锁内推进 Session 的 activeRound 指针。
//
// 复用 revision CAS：指针是 Round 的唯一本地锚点，不走“最后写入者获胜”。updatedAt 不回退。
func (u *UseCase) publishActiveRound(
	current *mutation,
	running *session.RunningState,
	round *session.ActiveRound,
) (*session.RunningState, error) {
	next := *running
	next.Revision = running.Revision + 1
	next.UpdatedAt = nowAfter(u.now(), running.UpdatedAt)
	next.ActiveRound = round
	if err := u.deps.States.CompareAndSwapState(current.lock, running.Revision, &next); err != nil {
		return nil, err
	}
	current.state = &next
	return &next, nil
}

// readRecordSnapshot 读取 Record 的稳定快照。
func (u *UseCase) readRecordSnapshot(sessionID, recordName string) (*store.RecordSnapshot, error) {
	return u.deps.Store.ReadRecordSnapshot(sessionID, recordName)
}

// requireRecordExists 只断言 Record 定义存在。
func (u *UseCase) requireRecordExists(sessionID, recordName string) error {
	definition, err := u.deps.Store.ReadRecordDefinition(sessionID, recordName)
	if err != nil {
		return err
	}
	if definition == nil {
		return recordNotFoundError(recordName)
	}
	return nil
}

// recordRulesRevision 返回 Record HEAD 的 desired rules revision。
func (u *UseCase) recordRulesRevision(sessionID, recordName string) (int, error) {
	current, err := u.deps.Store.ReadRecordCurrent(sessionID, recordName)
	if err != nil {
		return 0, err
	}
	if current == nil {
		return 0, recordNotFoundError(recordName)
	}
	return current.Head.Desired.RulesRevision, nil
}

// roundLedgerUnavailable 构造“Round 账本读不到”的稳定错误。
func (u *UseCase) roundLedgerUnavailable(sessionID, recordName, roundID string, cause error) error {
	if cause != nil {
		return cause
	}
	return roundStateInvalidError(recordName, roundID, "", "ROUND_LEDGER_UNAVAILABLE")
}

// lifecycleData 组装 stop/abort 的成功结果。
func (u *UseCase) lifecycleData(
	current *mutation,
	recordName string,
	ledger store.RoundLedger,
) (RecordRoundLifecycleData, error) {
	record, err := u.readRecordSummary(current.state, recordName)
	if err != nil {
		return RecordRoundLifecycleData{}, err
	}
	return RecordRoundLifecycleData{Record: record, Round: projectRound(ledger, nil)}, nil
}
