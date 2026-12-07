package create

import (
	"context"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/install"
)

// runner 保存一次 `session new` 调用的全部上下文。
//
// 它按命令生命周期存活：不是全局状态，也不跨调用复用。state 是当前 durable creating 状态的
// 内存缓存，每次 CAS 成功后更新；发布 running 或删除 state 后置空，避免后续步骤误用旧 revision。
type runner struct {
	deps Deps
	// prov 是 candidate 装配（计划、checkpoint、握手、清理）的共享实现。
	prov         provision.Deps
	input        validatedInput
	installation install.Installation
	operationID  string

	// stage 是最近一个已完成/正在进行的创建阶段的进程内标记。
	//
	// 对外的 stage/审计事实一律取自 durable state（`r.state.Stage`），不要用这个字段代替：
	// 它只看得到本进程的内存状态，crash recovery 读不到。
	stage string
	// warnings 收集成功路径上的非致命诊断。
	warnings []protocol.Warning

	// sessionID 是本名预留的不可变 UUID。
	sessionID string
	// bindingID 是本次 autoAttachPlan 将要使用的绑定 UUID。
	bindingID string
	// autoPlan 是在取 name 锁之前算好的 canonical workspace 计划。
	//
	// name 锁不能与 attachments/session 锁嵌套，因此规划（reconcile + discovery）必须在取 name 锁
	// 之前完成；nil 表示本次调用不需要新建初始 state（复用了既有 creating/running）。
	autoPlan *session.AutoAttachPlan
	// state 是当前 creating state；为 nil 表示本调用已删除它或已发布 running。
	state *session.CreatingState
	// releaseNameReservation 表示 clean rollback 删除了 creating state，name 预留需要随后删除。
	releaseNameReservation bool
	// recovered 与 previousLifecycle 供公开 DTO 表达“收敛了旧状态”。
	recovered         bool
	previousLifecycle *session.Status
}

// execute 按固定锁序推进整个创建事务。
func (r *runner) execute(ctx context.Context) (Result, error) {
	bindingID, err := r.deps.NewUUID()
	if err != nil {
		return Result{}, internalError("Workspace binding ID could not be generated")
	}
	r.bindingID = bindingID
	// 只有“可能新建初始 state”的路径需要 workspace 计划；它在取 name 锁之前算好，避免
	// `name lock → attachments lock` 的嵌套。
	needsPlan, err := r.needsAutoAttachPlan()
	if err != nil {
		return Result{}, err
	}
	if needsPlan {
		autoPlan, err := r.deps.Attachments.AutoAttachPlanFor(r.operationID, bindingID)
		if err != nil {
			return Result{}, err
		}
		r.autoPlan = &autoPlan
	}

	// 1. name 锁下预留名称并发布 initial creating state（所有外部 effect 的 write-ahead 屏障）。
	nameLock, err := r.acquireNameLock()
	if err != nil {
		return Result{}, err
	}
	reservation, reserveErr := r.reserve(nameLock)
	release := r.deps.Locks.Release(nameLock)
	if reserveErr != nil {
		// name 锁释放失败是次生失败：这里保留更早的原始原因，避免掩盖真正的问题。
		return Result{}, wrapError(reserveErr)
	}
	if !release.Released {
		return Result{}, lockReleaseError("name", release.Reason)
	}

	if reservation.running != nil {
		// 同名 new 崩溃留下的 running + creationCommit：不重新 spawn，只收敛 attachment/name/marker。
		r.sessionID = reservation.running.ID
		r.recovered = reservation.recovered
		r.previousLifecycle = reservation.previousLifecycle
		return r.executeMarkerPending(reservation.running)
	}
	r.sessionID = reservation.state.ID
	r.recovered = reservation.recovered
	r.previousLifecycle = reservation.previousLifecycle
	r.state = reservation.state

	// 2. UUID session 锁下推进 candidate；name 锁不再嵌套。
	r.stage = stagePrepareState
	sessionLock, err := r.deps.Locks.Acquire(storage.SessionLockResource(r.sessionID),
		lock.OperationSessionNew, r.operationID)
	if err != nil {
		return Result{}, err
	}
	running, ensureErr := r.ensureRunning(ctx, sessionLock)
	releaseResult := r.deps.Locks.Release(sessionLock)
	if ensureErr != nil {
		if r.releaseNameReservation {
			// 清洁回滚已删除 creating state：释放 name 预留，让同名重试从零开始。
			r.deleteNameReservation()
		}
		if !releaseResult.Released {
			r.attachLockDetail(ensureErr, "session", releaseResult.Reason)
		}
		return Result{}, wrapError(ensureErr)
	}
	if !releaseResult.Released {
		// running 已发布，不能因为锁清理失败把可用 Session 伪装成失败。
		r.warn(warningLockReleaseFailed,
			"The session is running, but its mutation lock could not be released safely.",
			protocol.Object{"reasonCode": string(releaseResult.Reason)})
	}

	// 3. running 之后完成初始 attachment（new-commit 事务 → name active → marker clear）。
	//
	// 这三步必须按固定顺序执行：attachment/session 锁全部释放后才做 name CAS，name 锁释放后才
	// 重新取得 session 锁清除 marker。marker clear 是 `session new` 的 durable success
	// linearization point；失败时保留已证明健康的 running 实例与 pending marker。
	r.stage = stagePersistReady
	return r.finalize(running)
}

// needsAutoAttachPlan 判断本次调用是否可能需要发布新的初始 state。
//
// 它只是一次只读预检：nil 记录、reserved 记录指向缺失 state 都需要新建 state。记录在预检与取锁
// 之间被别人改写时，reserve 会按最新记录走既有路径；若最终仍需新建 state 而计划缺失，则返回
// `SESSION_STATE_CONFLICT` 让调用方重试，绝不在持 name 锁时反向获取 attachment 锁。
func (r *runner) needsAutoAttachPlan() (bool, error) {
	record, err := r.deps.Repository.ReadNameRecord(r.input.name)
	if err != nil {
		return false, err
	}
	if record == nil {
		return true, nil
	}
	if record.Phase != session.NamePhaseReserved {
		return false, nil
	}
	state, err := r.deps.Repository.ReadState(record.SessionID)
	if err != nil {
		return false, err
	}
	return state == nil, nil
}

// executeMarkerPending 收敛“同名 new 崩溃后留下的 running + creationCommit”。
//
// 这条路径不重新 spawn、不做 preflight：durable running 实例已经过验证。auto-attach-pending
// 重放原 plan，attachment-verified + reserved name 完成 name CAS，active name + attachment-verified
// 只完成最终 session CAS；任何其它组合都是 name 索引损坏。
func (r *runner) executeMarkerPending(running *session.RunningState) (Result, error) {
	r.stage = stagePersistReady
	return r.finalize(running)
}

// finalize 完成 attachment 事务、name 激活与 marker 清除。
func (r *runner) finalize(running *session.RunningState) (Result, error) {
	finalized, warnings, err := r.deps.Attachments.FinalizePendingCreation(r.sessionID)
	if err != nil {
		return Result{}, autoAttachFailure(running, err)
	}
	if finalized == nil || finalized.CreationCommit != nil {
		return Result{}, autoAttachFailure(running, internalError("Session creation finalization is incomplete"))
	}
	r.warnings = append(r.warnings, warnings...)
	statePath, err := r.deps.Repository.StatePath(r.sessionID)
	if err != nil {
		return Result{}, err
	}
	return Result{
		State:             finalized,
		StatePath:         statePath,
		Changed:           true,
		Recovered:         r.recovered,
		PreviousLifecycle: r.previousLifecycle,
		Warnings:          r.warnings,
	}, nil
}

// autoAttachFailure 把初始 attachment 失败包装成 SESSION_AUTO_ATTACH_FAILED。
//
// 它不停止、不删除已经健康的 Whistle instance：调用方拿到的 details 明确说明实例仍在 running。
func autoAttachFailure(running *session.RunningState, cause error) error {
	pe := protocol.FromError(cause)
	details := protocol.Object{
		"sessionCreated": true,
		"sessionId":      running.ID,
		"lifecycle":      string(running.Lifecycle()),
		"proxyReady":     true,
		"attached":       false,
	}
	if pe != nil {
		details["reasonCode"] = pe.Code
	}
	return protocol.Wrap(cause, protocol.CategoryOperational, CodeAutoAttachFailed,
		"Session is running, but its workspace attachment could not be finalized", details).
		WithHints(protocol.Hint{
			Code:    "SESSION_RETRY_NEW",
			Kind:    protocol.HintRecovery,
			Message: "Run `session new` with the same name to converge the interrupted creation.",
			Command: protocol.HintCommandOrNil([]string{"session", "new"}, running.Name),
		})
}

// reservation 是 name 预留阶段的结论。
type reservation struct {
	// state 是可直接继续推进的 creating state。
	state *session.CreatingState
	// running 非 nil 表示同名 name 指向一个仍带 creationCommit 的 running 实例：本次调用不
	// 重新 spawn，只完成 attachment/name/marker 收尾。
	running *session.RunningState
	// recovered 表示复用了上一次中断的预留/创建。
	recovered bool
	// previousLifecycle 是收敛前的 lifecycle。
	previousLifecycle *session.Status
}

// reserve 在持有 name 锁时决定“新建”还是“复用同名预留”。
//
// 规则：
//   - 没有 name 记录：生成新 UUID 与 operation，写 reserved 记录与初始 creating state；
//   - reserved 记录 + 缺失 state：写 name/state 崩溃窗口（还没发生任何外部 effect），复用同一 UUID
//     与 operation 重新发布初始 state；
//   - reserved 记录 + creating state：规范化输入不一致时报 SESSION_NEW_RETRY_CONFLICT，否则复用；
//   - 其它 lifecycle：SESSION_ALREADY_EXISTS，needs-recovery 则 SESSION_NEEDS_RECOVERY。
func (r *runner) reserve(nameLock *lock.Handle) (reservation, error) {
	record, err := r.deps.Repository.ReadNameRecord(r.input.name)
	if err != nil {
		return reservation{}, err
	}
	if r.input.retryID != "" && (record == nil || record.SessionID != r.input.retryID) {
		return reservation{}, operationalError(session.CodeStateConflict, "Creation changed while preparing retry", nil)
	}
	if record == nil {
		if r.input.profilesSkipped {
			return reservation{}, operationalError(session.CodeStateConflict, "Session changed while preparing profiles; retry `session new`", nil)
		}
		// name 映射缺失时仍要先看同名未完成 kill 回执：否则新 Session 会与一次还没收尾的
		// destructive audit 共用同一个可复用 name，后续 kill 的 name 收尾会误删新映射。
		if err := r.assertNoUnfinishedKill(); err != nil {
			return reservation{}, err
		}
		return r.startFresh(nameLock)
	}
	if err := r.deps.Locks.AssertOwned(nameLock); err != nil {
		return reservation{}, err
	}
	state, err := r.deps.Repository.ReadState(record.SessionID)
	if err != nil {
		return reservation{}, err
	}
	if state == nil {
		if record.Phase == session.NamePhaseActive {
			return reservation{}, indexCorruptError(r.input.name, "active-record-without-state")
		}
		return r.resumeReservedOnly(nameLock, record)
	}
	meta := state.Identity()
	if meta.Name != record.Name || meta.CreationOperationID != record.CreationOperationID {
		return reservation{}, indexCorruptError(r.input.name, "state-name-mismatch")
	}
	if record.Phase == session.NamePhaseActive {
		if running, ok := state.(*session.RunningState); ok && running.CreationCommit != nil {
			// active name 只允许 attachment-verified marker 的最终 session CAS；auto-attach-pending
			// 配 active name 说明 marker 与 name 推进顺序被破坏，不能从这种状态猜计划。
			if running.CreationCommit.Phase != "attachment-verified-name-pending" {
				return reservation{}, indexCorruptError(r.input.name, "creation-marker-phase")
			}
			previous := session.StatusRunning
			return reservation{running: running, recovered: true, previousLifecycle: &previous}, nil
		}
		return reservation{}, existingSessionError(state)
	}
	if running, ok := state.(*session.RunningState); ok && running.CreationCommit != nil {
		// reserved 记录 + running + marker：按 state/name 两侧收敛，绝不创建第二个 Session。
		previous := session.StatusRunning
		if running.CreationCommit.Phase == "auto-attach-pending" {
			// 重放原 plan 前必须确认 retry 仍从原 canonical workspace 发起：换一个目录会让
			// autoAttachPlan 指向另一个 workspace，等于把初次创建改绑到别处。
			current, err := r.deps.Attachments.CurrentWorkspace()
			if err != nil {
				return reservation{}, err
			}
			if current.Path != running.CreationCommit.AutoAttachPlan.Cwd {
				return reservation{}, operationalError(CodeNewRetryConflict,
					"An interrupted creation was started from a different workspace",
					protocol.Object{"sessionId": running.ID, "name": running.Name})
			}
		} else if running.CreationCommit.Phase != "attachment-verified-name-pending" {
			return reservation{}, indexCorruptError(r.input.name, "creation-marker-phase")
		}
		return reservation{running: running, recovered: true, previousLifecycle: &previous}, nil
	}
	if state.Lifecycle() != session.StatusCreating {
		// state 已经收敛到其它 lifecycle：reserved 记录说明上一次收尾在 name 激活前崩溃。
		// 这里顺手把记录推进到 active，让后续按 name 解析不再停在“创建中”。
		if record.Phase == session.NamePhaseReserved {
			if err := r.deps.Repository.UpdateNameRecord(nameLock, record.Activated(r.deps.Clock)); err != nil {
				return reservation{}, err
			}
		}
		return reservation{}, existingSessionError(state)
	}
	creating := state.(*session.CreatingState)
	if creating.Operation.Profiles != nil && creating.Operation.ProfileSnapshot == nil {
		return reservation{}, snapshotRecoveryError(creating.ID, creating.Name, "CREATION_SNAPSHOT_MISSING")
	}
	if creating.Operation.NormalizedOptionsDigest != r.input.digest {
		return reservation{}, operationalError(CodeNewRetryConflict,
			"An interrupted creation for this name used different options",
			protocol.Object{"sessionId": creating.ID, "name": creating.Name})
	}
	if err := r.restoreCreatingSnapshot(creating); err != nil {
		return reservation{}, err
	}
	previous := session.StatusCreating
	r.sessionID = creating.ID
	// 复用上一次调用已发布的 creating state：reservation 与 state 都已存在，因此这是一次收敛而不是
	// 全新创建。Candidate 是否为 nil 只影响是否需要先 reconcile，不影响 recovered 的语义。
	return reservation{state: creating, recovered: true, previousLifecycle: &previous}, nil
}

// assertNoUnfinishedKill 拒绝在存在同名未完成 kill 回执时生成新 UUID。
//
// 契约的 state-absent 矩阵要求 `new` 在这里返回 SESSION_KILL_IN_PROGRESS，并给出用 UUID 重试
// kill 的 hint：name 可能马上被新 Session 复用，因此重试必须指向旧 UUID。
func (r *runner) assertNoUnfinishedKill() error {
	if r.deps.KillReceipts == nil {
		return nil
	}
	receipts, err := r.deps.KillReceipts.UnfinishedReceiptsByName(r.input.name)
	if err != nil {
		return err
	}
	if len(receipts) == 0 {
		return nil
	}
	details := protocol.Object{"name": r.input.name, "sessionId": receipts[0].SessionID}
	return operationalError(CodeKillInProgress,
		"A previous session with this name is still being permanently deleted", details).
		WithHints(protocol.Hint{
			Code:    "SESSION_RETRY_KILL",
			Kind:    protocol.HintRecovery,
			Message: "Finish the kill with this UUID before creating a new session with the same name.",
			Command: protocol.HintCommandOrNil([]string{"session", "kill"}, receipts[0].SessionID),
		})
}

// startFresh 发布新的 reserved name 记录与初始 creating state。
//
// CreateState 内部会重新读回 state 并逐字节确认；只有确认成功，调用方才允许开始 storage/config/
// process 等外部副作用。
func (r *runner) startFresh(nameLock *lock.Handle) (reservation, error) {
	sessionID, err := r.deps.NewUUID()
	if err != nil {
		return reservation{}, internalError("Session ID could not be generated")
	}
	record := session.NewNameRecord(r.input.name, sessionID, r.operationID, r.deps.Clock)
	if err := r.deps.Repository.CreateNameRecord(nameLock, record); err != nil {
		return reservation{}, err
	}
	r.sessionID = sessionID
	state, err := r.initialState(sessionID, r.operationID)
	if err != nil {
		r.dropReservation(nameLock, sessionID)
		return reservation{}, err
	}
	if err := r.publishInitialState(nameLock, state); err != nil {
		if state.Operation.ProfileSnapshot == nil {
			r.dropReservation(nameLock, sessionID)
		}
		return reservation{}, err
	}
	return reservation{state: state}, nil
}

// resumeReservedOnly 处理“reserved 记录指向缺失 state”的崩溃窗口。
//
// Whistle effect 一定发生在 state 重读之后。若已有完整创建快照，重放该快照；否则按原无 effect
// 窗口规划输入。保留同一 UUID/operation，不覆盖未知目录内容。
func (r *runner) resumeReservedOnly(nameLock *lock.Handle, record *session.NameRecord) (reservation, error) {
	existing, err := r.deps.Repository.ReadCreationSnapshot(record.SessionID)
	if err != nil {
		return reservation{}, err
	}
	if existing != nil {
		if err := r.useSnapshot(*existing, record.SessionID, record.CreationOperationID); err != nil {
			return reservation{}, err
		}
	} else if r.input.profilesSkipped {
		// 预检跳过了源 profile，且没有可信快照可重放；空 seed 不是合法的新创建计划。
		return reservation{}, operationalError(session.CodeStateConflict, "Session changed while preparing profiles; retry `session new`", nil)
	}
	state, err := r.initialState(record.SessionID, record.CreationOperationID)
	if err != nil {
		return reservation{}, err
	}
	if err := r.publishInitialState(nameLock, state); err != nil {
		return reservation{}, err
	}
	r.sessionID = record.SessionID
	return reservation{state: state, recovered: true}, nil
}

// dropReservation 在初始 state 发布失败时释放刚写的 name 预留。
//
// 没有发生任何外部 effect，名称不应被一个不存在的 Session 永久占用；删除失败时保留记录，下一次
// 同名 `new` 会按 reserved-only 窗口继续收敛。
func (r *runner) dropReservation(nameLock *lock.Handle, sessionID string) {
	_ = r.deps.Repository.DeleteNameRecord(nameLock, r.input.name, sessionID)
}

// initialState 构造 revision=1 的 reserved creating state。
func (r *runner) initialState(sessionID, creationOperationID string) (*session.CreatingState, error) {
	incarnationID, err := r.deps.NewUUID()
	if err != nil {
		return nil, internalError("Session incarnation could not be generated")
	}
	if r.autoPlan == nil {
		// 预检之后记录被并发改写成了“需要新建 state”的形态：不在持 name 锁时回头取 attachment 锁。
		return nil, operationalError(session.CodeStateConflict,
			"Session reservation changed while planning its workspace attachment; retry `session new`",
			protocol.Object{"name": r.input.name, "reason": "workspace-plan-unavailable"})
	}
	// autoAttachPlan 必须在首次 durable 写入前冻结：真实 workspace、选定 binding root、hash 与
	// 期望的既有 binding digest 都随 creating state 落盘，crash retry 不重新读 PWD。
	plan := *r.autoPlan
	plan.OperationID = creationOperationID
	plan.BindingID = r.bindingID
	operation := session.CreatingOperation{
		Profiles:                r.input.profiles,
		Kind:                    "new",
		OperationID:             creationOperationID,
		IncarnationID:           incarnationID,
		NormalizedOptionsDigest: r.input.digest,
		RequestedPort:           r.input.requestedPort,
		AutoAttachPlan:          plan,
	}
	state, err := session.NewCreatingState(session.NewCreatingInput{
		ID:           sessionID,
		Name:         r.input.name,
		Operation:    operation,
		LaunchIntent: r.input.intent,
		Clock:        r.deps.Clock,
	})
	if err != nil {
		return nil, err
	}
	if r.input.profiles != nil {
		if r.input.snapshot == nil {
			for i := range r.input.seed.Values.Values {
				r.input.seed.Values.Values[i].UpdatedAt = state.CreatedAt
			}
			r.input.snapshot = &session.CreationSnapshot{SchemaVersion: 1, SessionID: sessionID, OperationID: creationOperationID, Name: r.input.name, InputDigest: r.input.digest, Profiles: *r.input.profiles, Rules: r.input.seed.Rules, Values: r.input.seed.Values}
		}
		_, ref, err := session.EncodeCreationSnapshot(*r.input.snapshot)
		if err != nil {
			return nil, err
		}
		state.Operation.ProfileSnapshot = &ref
	}
	return state, nil
}

// acquireNameLock 获取本 name 的 mutation 锁。
func (r *runner) acquireNameLock() (*lock.Handle, error) {
	return r.deps.Locks.Acquire(storage.SessionNameLockResource(r.input.name),
		lock.OperationSessionNew, r.operationID)
}

// deleteNameReservation 在 clean rollback 之后删除 reserved name 记录。
//
// 需要先释放 session 锁再获取 name 锁（不允许嵌套）；失败时保留记录，下一次同名 `new` 会按
// reserved-only 窗口继续收敛。
func (r *runner) deleteNameReservation() {
	nameLock, err := r.acquireNameLock()
	if err != nil {
		return
	}
	_ = r.deps.Repository.DeleteNameRecord(nameLock, r.input.name, r.sessionID)
	_ = r.deps.Locks.Release(nameLock)
}

// warn 追加一条成功路径诊断。
func (r *runner) warn(code, message string, details protocol.Object) {
	warning := protocol.Warning{Code: code, Message: message}
	if len(details) > 0 {
		warning.Details = details
	}
	r.warnings = append(r.warnings, warning)
}

// attachLockDetail 把次生锁失败写进主错误 details，不改变主错误的 code 与退出码。
func (r *runner) attachLockDetail(err error, resource string, reason lock.ReleaseReason) {
	pe := protocol.FromError(wrapError(err))
	if pe == nil {
		return
	}
	pe.Details["unreleasedLock"] = resource
	pe.Details["lockReleaseReason"] = string(reason)
}

// lockReleaseError 构造锁释放失败错误。
func lockReleaseError(resource string, reason lock.ReleaseReason) *protocol.Error {
	return operationalError(CodeLockReleaseFailed, "Session mutation lock could not be released safely",
		protocol.Object{"resource": resource, "reasonCode": string(reason)})
}

// indexCorruptError 构造 name 索引损坏错误。
func indexCorruptError(name, reason string) *protocol.Error {
	return operationalError(session.CodeNameIndexCorrupt, "Session name index is inconsistent",
		protocol.Object{"name": name, "reason": reason})
}

// existingSessionError 把已存在的同名 Session 映射成稳定错误。
func existingSessionError(state session.State) error {
	meta := state.Identity()
	details := protocol.Object{"sessionId": meta.ID, "name": meta.Name, "status": string(state.Lifecycle())}
	if state.Lifecycle() == session.StatusNeedsRecovery {
		details["origin"] = recoveryOrigin(state)
		return operationalError(CodeNeedsRecovery,
			"Session has residual resources that must be recovered first", details)
	}
	return operationalError(CodeAlreadyExists, "A session with this name already exists", details)
}

// recoveryOrigin 读取 needs-recovery 的 origin，只用于公开 details。
func recoveryOrigin(state session.State) string {
	switch typed := state.(type) {
	case *session.RecoveringNewState:
		return string(typed.Origin)
	case *session.RecoveringStartState:
		return string(typed.Origin)
	case *session.RecoveringStopState:
		return string(typed.Origin)
	default:
		return ""
	}
}

// publishInitialState 将完整快照与 state 交给同一仓库按 write-ahead 顺序发布。
func (r *runner) publishInitialState(h *lock.Handle, state *session.CreatingState) error {
	if r.input.snapshot == nil {
		return r.deps.Repository.CreateState(h, state)
	}
	return r.deps.Repository.CreateState(h, state, *r.input.snapshot)
}
