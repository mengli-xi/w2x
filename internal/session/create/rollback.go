package create

import (
	"context"
	"errors"

	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/plan"
)

// rollbackCandidate 在独立的回滚 deadline 内清理一个 candidate。
//
// 具体的进程判定、owned artifact 删除与 cleanup checkpoint 顺序由 provision.Cleanup 实现：
// `session start` 用同一份实现回滚（但不删除 Whistle storage）。创建失败时必须删除本次 candidate
// 独占的新 storage。
func (r *runner) rollbackCandidate(
	parent context.Context,
	sessionLock *lock.Handle,
	p plan.Plan,
) (provision.CleanupOutcome, error) {
	r.stage = stageRollback
	outcome, err := r.prov.Cleanup(parent, provision.CleanupOptions{
		Plan:                 p,
		RemoveStorage:        true,
		MilestoneEstablished: r.milestoneEstablished,
		PersistStep: func(step session.CandidateCleanupStep) error {
			return r.appendCleanupStep(sessionLock, step)
		},
	})
	if err != nil {
		var local *provision.LocalError
		if errors.As(err, &local) {
			return provision.CleanupOutcome{}, &abortError{kind: abortLocal, err: local.Err}
		}
		return provision.CleanupOutcome{}, err
	}
	return outcome, nil
}

// milestoneEstablished 报告本 candidate 是否已建立 port ownership milestone。
//
// spawn-observed/preflight 说明 `status.storage` 已匹配，此时 stop 的所有权证明成立；spawn-started
// 及更早阶段证明失败时只能等待自然退出，不能对未证明的 PID 发信号。
func (r *runner) milestoneEstablished() bool {
	if r.state == nil || r.state.Candidate == nil {
		return false
	}
	switch r.state.Candidate.Stage {
	case session.CandidateStageSpawnObserved, session.CandidateStagePreflight:
		return true
	default:
		return false
	}
}

// appendCleanupStep 把已完成（或已确认无需执行）的清理步骤追加进 candidate 证据。
//
// 追加式 checkpoint 让崩溃后的 reconcile 能区分“已确认 gone/已删除”和“尚未验证”，而不是每次
// 重验旧进程或旧文件；重复记录同一步骤是幂等 no-op。
func (r *runner) appendCleanupStep(sessionLock *lock.Handle, step session.CandidateCleanupStep) error {
	candidate := r.state.Candidate
	if candidate == nil {
		return internalError("No candidate to record cleanup for")
	}
	for _, existing := range candidate.Cleanup {
		if existing == step {
			return nil
		}
	}
	updated := *candidate
	updated.Cleanup = append(append([]session.CandidateCleanupStep(nil), candidate.Cleanup...), step)
	return r.casCreating(sessionLock, session.CreationStage(candidate.Stage), &updated, r.state.RetiredCandidates)
}

// failCreation 处理“没有活跃 candidate”的失败收尾。
//
// 清理完整的失败必须删除 creating state 与 name 预留，只保留原始错误；state 删除失败时保留现场，
// 让下一次同名 new 继续收敛，而不是假装名称已经释放。
func (r *runner) failCreation(sessionLock *lock.Handle, cause error) error {
	var abort *abortError
	if errors.As(cause, &abort) {
		return abort.err
	}
	pe := describe(cause)
	if r.state == nil || r.state.Candidate != nil {
		return pe
	}
	// creating state 之前在 session 目录下发布了初始 rules/values 配置；DeleteCreatingState 只移除空
	// 目录，因此必须先删除本包自己写入的配置子树。遇到未知内容时保留现场（stateRetained），
	// 由下一次同名 new 或显式 kill 处理，而不是递归删除不属于本次创建的东西。
	if _, err := store.RemoveSessionConfig(r.deps.Paths, r.sessionID); err != nil {
		pe.Details["stateRetained"] = true
		pe.Details["configRetained"] = true
		return pe
	}
	if err := r.deps.Repository.DeleteCreatingState(sessionLock, r.state.Revision, r.sessionID); err != nil {
		pe.Details["stateRetained"] = true
		return pe
	}
	r.state = nil
	r.releaseNameReservation = true
	return pe
}

// publishNeedsRecovery 把无法完整清理的 creating state 收敛成 needs-recovery/origin:new。
//
// 它保存原始错误（priorError）、typed residuals 与一条有界失败审计；同名再次 `new` 会返回
// SESSION_NEEDS_RECOVERY，而不是重新烧一个 candidate。
func (r *runner) publishNeedsRecovery(
	sessionLock *lock.Handle,
	cause error,
	residuals []session.Residual,
	code, message string,
) error {
	pe := describe(cause)
	audit := append(append([]session.FailureAuditEntry(nil), r.state.FailureAudit...), session.FailureAuditEntry{
		Code:       pe.Code,
		Stage:      string(r.state.Stage),
		OccurredAt: r.now(),
	})
	if len(audit) > session.MaxFailureAuditEntries {
		audit = audit[len(audit)-session.MaxFailureAuditEntries:]
	}
	meta := r.state.Meta
	meta.Revision = r.state.Revision + 1
	meta.UpdatedAt = r.nextUpdatedAt()
	next := &session.RecoveringNewState{
		Meta:              meta,
		Status:            session.StatusNeedsRecovery,
		Origin:            session.RecoveryOriginNew,
		Operation:         r.state.Operation,
		Stage:             r.state.Stage,
		Candidate:         r.state.Candidate,
		RetiredCandidates: r.state.RetiredCandidates,
		PriorError:        provision.PriorErrorFrom(pe),
		Residuals:         provision.CapResiduals(residuals),
		FailureAudit:      audit,
	}
	if err := r.deps.Repository.CompareAndSwapState(sessionLock, r.state.Revision, next); err != nil {
		return &abortError{kind: abortLocal, err: err}
	}
	r.state = nil
	result := operationalError(code, message, protocol.Object{
		"sessionId": r.sessionID,
		"name":      r.input.name,
		"origin":    string(session.RecoveryOriginNew),
		// durable stage 是 checkpoint 名（reserved/candidate-planned/...），不能直接进 error details：
		// session-new §8 的 stage 是固定 enum，必须先折算。
		"stage": errorStage(next.Stage),
		"priorError": protocol.Object{
			"category": string(pe.Category),
			"code":     pe.Code,
			"message":  pe.Message,
			"details":  pe.Details,
		},
		"residuals": provision.ResidualDetails(next.Residuals),
	})
	return &abortError{kind: abortRecoveryPublished, err: result}
}

// errorStage 把 durable creation stage 折算成 session-new §8 的固定 stage enum。
//
// durable stage 是 checkpoint 名，比对外枚举更细（还区分 spawn-started/spawn-observed）。对外只发布
// 契约枚举值，避免 Agent 依赖会随 checkpoint 调整而变化的内部名字；未知/缺省值按 rollback 处理，
// 因为到达 needs-recovery 说明失败收尾没有完成。
func errorStage(stage session.CreationStage) string {
	switch stage {
	case session.StageReserved:
		return stagePrepareState
	case session.StageCandidatePlanned, session.StageSpawnStarted:
		return stageSpawn
	case session.StageSpawnObserved:
		return stageIdentity
	case session.StagePreflight:
		return stagePreflight
	case session.StagePublishingRunning:
		return stagePersistReady
	default:
		return stageRollback
	}
}

// reconcileStaleCandidate 清理上一次创建遗留的 candidate。
//
// 只有在 ownership evidence 能证明清理完整时才继续本次创建；否则进入 needs-recovery，绝不为恢复名称
// 而 signal 未证明归属的 PID。
func (r *runner) reconcileStaleCandidate(ctx context.Context, sessionLock *lock.Handle) error {
	candidate := r.state.Candidate
	p, err := r.prov.RebuildPlan(r.sessionID, r.state.LaunchIntent, candidate.Plan)
	if err != nil {
		return err
	}
	r.warn(warningStaleAttemptRecovered,
		"An interrupted creation candidate was reconciled before retrying.",
		protocol.Object{"stage": string(candidate.Stage), "port": candidate.Plan.Port})
	outcome, rollbackErr := r.rollbackCandidate(ctx, sessionLock, p)
	if rollbackErr != nil {
		return rollbackErr
	}
	if !outcome.Complete {
		cause := operationalError(CodeRollbackIncomplete,
			"Previous interrupted creation could not be cleaned up", nil)
		return r.publishNeedsRecovery(sessionLock, cause, outcome.Residuals,
			CodeNeedsRecovery, "Session has residual resources that must be recovered first")
	}
	if err := r.retireCandidate(sessionLock, "stale-attempt-cleaned"); err != nil {
		return &abortError{kind: abortLocal, err: err}
	}
	r.recovered = true
	return nil
}
