package create

import (
	"context"
	"errors"
	"strconv"
	"time"

	"w2x/internal/config/materialize"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/plan"
)

// abortKind 区分两种“不要继续回滚”的失败。
type abortKind int

const (
	// abortLocal 表示失败发生在本地状态边界（CAS/IO/锁）：必须保留现场，不能继续删除或重写状态。
	abortLocal abortKind = iota
	// abortRecoveryPublished 表示 needs-recovery 已持久化：调用方只能原样返回该错误。
	abortRecoveryPublished
)

// abortError 包装上述两类终止性失败。
type abortError struct {
	kind abortKind
	err  error
}

// Error 返回内部错误的文本。
func (e *abortError) Error() string { return e.err.Error() }

// Unwrap 保留 errors.Is/As 语义。
func (e *abortError) Unwrap() error { return e.err }

// portCollision 表示 port ownership milestone 之前的端口碰撞。
//
// 它只由自动端口路径使用：显式端口碰撞直接返回 SESSION_PORT_IN_USE，不换端口。
type portCollision struct {
	reason string
}

// Error 返回稳定原因码。
func (e *portCollision) Error() string { return "port collision: " + e.reason }

// ensureRunning 在同一 UUID session 锁下把 creating state 推进到 running。
//
// 自动端口最多 3 个 candidate，共用调用方给出的 30 秒单调 deadline；只有 ownership milestone
// 之前的碰撞才换端口。所有 candidate 都在 milestone 前碰撞时返回 SESSION_PORT_ALLOCATION_FAILED。
func (r *runner) ensureRunning(ctx context.Context, sessionLock *lock.Handle) (*session.RunningState, error) {
	if r.state.Candidate != nil {
		// 上一次创建留下了未收敛的 candidate：先按所有权证据清理，再开始新的 candidate。
		if err := r.reconcileStaleCandidate(ctx, sessionLock); err != nil {
			return nil, err
		}
	}
	// canonical 初始状态必须在任何 Whistle effect（spawn 或 managed list 写入）之前 durable 落盘：
	// 物化器写入的正文只能由 HEAD 解释，缺 HEAD 的“有正文没指针”窗口会让 drift 判定失去基线。
	// 完整创建快照先于 state 发布，且 Value 时间也在其中冻结，orphan 比较可逐字节复用。
	// Values 的时间已随完整快照冻结；retry 不再按本次时钟重建内容。
	if err := r.deps.Rules.EnsureSessionInitialized(ctx, r.sessionID,
		r.state.Operation.OperationID, r.state.CreatedAt, sessionLock, r.input.seed); err != nil {
		return nil, r.failCreation(sessionLock, err)
	}
	deadline := r.deps.Clock.Now().Add(r.prov.Limits.StartDeadline)
	var cause error
	// 尝试预算按“本次调用”计数，而不是按 retiredCandidates 的长度起算：
	//   - reconcile 退休的 candidate 属于上一次调用，§7.4 要求“清理完整后本次调用继续创建”，
	//     不能因为它已经占了一条摘要就让本次调用少一次甚至零次尝试；
	//   - retiredCandidates 是有界历史（最多 MaxRetiredCandidates 条），用它当起始序号还会让
	//     candidate plan 的 index 超出 schema 允许的 0..MaxCandidateCount-1。
	// index 因此是本次调用的尝试序号；退休摘要里的 index 只是历史诊断，可以重复。
	for attempt := 0; attempt < session.MaxCandidateCount; attempt++ {
		if r.remaining(deadline) <= 0 {
			cause = operationalError(CodeStartTimeout,
				"Whistle did not become ready before the startup deadline", nil)
			break
		}
		port, auto, err := r.resolvePort(attempt)
		if err != nil {
			cause = err
			break
		}
		p, err := r.prov.BuildPlan(r.sessionID, r.state.LaunchIntent, r.installation, attempt, port)
		if err != nil {
			cause = err
			break
		}
		candidateCtx, cancel := context.WithTimeout(ctx, r.remaining(deadline))
		running, collision, err := r.attemptCandidate(candidateCtx, sessionLock, p, attempt, deadline, auto)
		cancel()
		if running != nil {
			return running, nil
		}
		if collision {
			// candidate 已被安全退休，换一个全新端口/storage/nonce 继续。
			continue
		}
		cause = err
		break
	}
	if cause == nil {
		cause = operationalError(CodePortAllocationFailed, "Unable to allocate a Whistle port", nil)
	}
	return nil, r.failCreation(sessionLock, cause)
}

// resolvePort 决定本次 candidate 使用的端口。
//
// 显式端口冲突直接返回 SESSION_PORT_IN_USE，不做自动重试；自动端口用 listen-on-zero 取得候选，
// probe 与真正 start 之间的 TOCTOU 由 candidate 重试处理。
func (r *runner) resolvePort(index int) (port int, auto bool, err error) {
	r.stage = stageAllocatePort
	if r.input.requestedPort != nil {
		requested := *r.input.requestedPort
		available, probeErr := r.prov.IsPortAvailable(requested)
		if probeErr != nil {
			return 0, false, operationalError(CodePortProbeFailed,
				"Whistle port could not be probed", protocol.Object{"port": requested})
		}
		if !available {
			return 0, false, operationalError(CodePortInUse,
				"The requested port is already in use", protocol.Object{"port": requested})
		}
		return requested, false, nil
	}
	allocated, allocateErr := r.prov.AllocatePort()
	if allocateErr != nil {
		return 0, true, operationalError(CodePortAllocationFailed,
			"Unable to allocate a Whistle port", protocol.Object{"candidateIndex": index})
	}
	return allocated, true, nil
}

// attemptCandidate 完成一个 candidate 的全部步骤。
//
// checkpoint 顺序与 effect 边界由 provision.Launch 统一保证：candidate-planned → spawn-started →
// spawn-observed → preflight，每步先 durable 写再做该阶段的外部 effect。
func (r *runner) attemptCandidate(
	ctx context.Context,
	sessionLock *lock.Handle,
	p plan.Plan,
	index int,
	deadline time.Time,
	auto bool,
) (*session.RunningState, bool, error) {
	r.stage = stagePrepareState
	outcome, err := r.prov.Launch(ctx, provision.LaunchOptions{
		Plan:     p,
		Index:    index,
		Deadline: deadline,
		Persist: func(stage session.CandidateStage, attempt *session.CandidateAttempt) error {
			return r.casCreating(sessionLock, session.CreationStage(stage), attempt, r.state.RetiredCandidates)
		},
	})
	if err != nil {
		if provision.IsLocal(err) {
			return nil, false, &abortError{kind: abortLocal, err: err}
		}
		if collision, ok := provision.AsCollision(err); ok {
			return r.candidateFailure(ctx, sessionLock, p, &portCollision{reason: collision.Reason}, auto)
		}
		if r.state.Candidate == nil {
			// 失败发生在 candidate-planned 落盘之前：没有需要清理的 ownership 证据，由
			// failCreation 删除 creating state 与 name 预留。
			return nil, false, err
		}
		return r.candidateFailure(ctx, sessionLock, p, err, auto)
	}
	if outcome.ConfigRetained {
		r.warn(warningTemporaryConfigRetained,
			"The session is running, but its generated Whistle config could not be removed.",
			protocol.Object{"reasonCode": "ARTIFACT_REMOVE_FAILED"})
	}

	checkpoint := r.state.Candidate
	if checkpoint == nil || checkpoint.Preflight == nil {
		return nil, false, &abortError{kind: abortLocal,
			err: internalError("Verified candidate evidence is missing")}
	}
	// 握手只做 capability 检查，HTTPS 基线与空 RuleSet 的渲染结果由物化器写入并 read-back 验证；
	// 失败按 candidate 失败处理（走同一回滚路径），不会发布一个“running 但规则未物化”的 Session。
	if err := r.deps.Rules.Bootstrap(ctx, materialize.Input{
		SessionID:   r.sessionID,
		Port:        p.Port,
		OperationID: r.state.Operation.OperationID,
		Lock:        sessionLock,
	}); err != nil {
		return r.candidateFailure(ctx, sessionLock, p, err, auto)
	}
	r.stage = stagePersistReady
	running, publishErr := r.publishRunning(sessionLock, p, checkpoint, *checkpoint.Preflight)
	if publishErr != nil {
		return nil, false, &abortError{kind: abortLocal, err: publishErr}
	}
	r.state = nil
	return running, false, nil
}

// candidateFailure 在 candidate 失败后执行有界清理。
//
// 清理完整时退休 candidate 并返回原始错误（自动端口碰撞返回 collision=true 让调用方换端口）；
// 清理不完整时发布 needs-recovery 并返回 SESSION_ROLLBACK_INCOMPLETE / SESSION_NEEDS_RECOVERY。
func (r *runner) candidateFailure(
	ctx context.Context,
	sessionLock *lock.Handle,
	p plan.Plan,
	cause error,
	auto bool,
) (*session.RunningState, bool, error) {
	if collision, ok := cause.(*portCollision); ok && !auto {
		// 显式端口在 milestone 之前被别的实例占用时没有下一个 candidate：碰撞事实必须转成用户可行动的
		// SESSION_PORT_IN_USE（operational/1）。原始 *portCollision 没有 protocol 语义，直接返回会被
		// 兜成 CLI_INTERNAL_ERROR，让 Agent 误以为这是内部缺陷。
		cause = operationalError(CodePortInUse,
			"The requested port is served by another instance",
			protocol.Object{"port": p.Port, "reasonCode": "PORT_COLLISION", "collisionReason": collision.reason})
	}
	outcome, rollbackErr := r.rollbackCandidate(ctx, sessionLock, p)
	if rollbackErr != nil {
		return nil, false, rollbackErr
	}
	if !outcome.Complete {
		return nil, false, r.publishNeedsRecovery(sessionLock, cause, outcome.Residuals,
			CodeRollbackIncomplete, "Session creation failed and cleanup is incomplete")
	}
	reason := "creation-failed"
	var collision *portCollision
	if auto && errors.As(cause, &collision) {
		reason = "port-collision"
	}
	if err := r.retireCandidate(sessionLock, reason); err != nil {
		return nil, false, &abortError{kind: abortLocal, err: err}
	}
	if auto && errors.As(cause, &collision) {
		return nil, true, nil
	}
	return nil, false, cause
}

// casCreating 推进 creating state 并更新内存缓存。
func (r *runner) casCreating(
	sessionLock *lock.Handle,
	stage session.CreationStage,
	candidate *session.CandidateAttempt,
	retired []session.RetiredCandidate,
) error {
	meta := r.state.Meta
	meta.Revision = r.state.Revision + 1
	meta.UpdatedAt = r.nextUpdatedAt()
	next := &session.CreatingState{
		Meta:              meta,
		Status:            session.StatusCreating,
		Stage:             stage,
		Operation:         r.state.Operation,
		Candidate:         candidate,
		RetiredCandidates: retired,
		FailureAudit:      r.state.FailureAudit,
	}
	if next.RetiredCandidates == nil {
		next.RetiredCandidates = []session.RetiredCandidate{}
	}
	if err := r.deps.Repository.CompareAndSwapState(sessionLock, r.state.Revision, next); err != nil {
		return err
	}
	r.state = next
	return nil
}

// retireCandidate 把已完整清理的候选换成一条有界退休摘要。
//
// 摘要列表是“最近 MaxRetiredCandidates 条”的历史，不是全量账本：满额时丢弃最旧一条，否则一个更长
// 的恢复序列会写出超过 schema 上限的 state，把本可收敛的创建永久卡在 SESSION_STATE_SCHEMA_INVALID。
func (r *runner) retireCandidate(sessionLock *lock.Handle, reason string) error {
	candidate := r.state.Candidate
	if candidate == nil {
		return internalError("No candidate to retire")
	}
	retired := append(append([]session.RetiredCandidate(nil), r.state.RetiredCandidates...), session.RetiredCandidate{
		CandidateID: candidate.Plan.CandidateID,
		Index:       candidate.Plan.Index,
		Port:        candidate.Plan.Port,
		Storage:     candidate.Plan.Storage,
		ReasonCode:  reason,
		RetiredAt:   r.now(),
	})
	if len(retired) > session.MaxRetiredCandidates {
		retired = retired[len(retired)-session.MaxRetiredCandidates:]
	}
	return r.casCreating(sessionLock, session.StageReserved, nil, retired)
}

// publishRunning 用单次 CAS 发布 running + `auto-attach-pending` marker。
//
// 该 CAS 是创建过程的线性化点：它之前的所有失败都走回滚，之后只做 attachment/name/marker 收尾。
// marker 与 running 必须在同一次写里发布，因此不存在“running 已对外可见但 attach intent 尚未
// durable”的窗口。真正对外成功点是 attachment service 的 marker clear CAS。
func (r *runner) publishRunning(
	sessionLock *lock.Handle,
	p plan.Plan,
	candidate *session.CandidateAttempt,
	preflight session.VerifiedPreflight,
) (*session.RunningState, error) {
	meta := r.state.Meta
	meta.Revision = r.state.Revision + 1
	meta.UpdatedAt = r.nextUpdatedAt()
	storageValue := session.ManagedStorageFromPlan(candidate.Plan)
	run := session.CurrentRun{
		IncarnationID: r.state.Operation.IncarnationID,
		AttemptID:     r.state.Operation.OperationID,
		CandidateID:   candidate.Plan.CandidateID,
		// 端口意图以冻结的创建 operation 为准：resume/retry 时命令行原文不能覆盖原始意图。
		RequestedPort:    r.state.Operation.RequestedPort,
		Storage:          storageValue,
		Installation:     candidate.Plan.Installation,
		ChildEnvironment: candidate.Plan.ChildEnvironment,
		ExpectedMain:     p.ExpectedMain,
		MetadataFile:     p.MetadataFile,
		ErrorFile:        p.ErrorFile,
		IdentityKey:      p.IdentityKey,
		IdentityNonce:    p.IdentityNonce,
		Metadata:         preflight.Metadata,
		APIPID:           preflight.APIPID,
		ProcessStartID:   preflight.ProcessStartID,
		WhistleVersion:   preflight.Version,
		Proxy: session.ProxyAddress{
			BindHost:   session.BindHost,
			Port:       p.Port,
			ControlURL: "http://127.0.0.1:" + strconv.Itoa(p.Port),
			LanURLs:    r.deps.LanURLs(p.Port),
			ObservedAt: preflight.ObservedAt,
		},
		StartedAt: preflight.ObservedAt,
	}
	commit := session.CreationCommit{
		OperationID:    r.state.Operation.OperationID,
		Phase:          "auto-attach-pending",
		AutoAttachPlan: r.state.Operation.AutoAttachPlan,
	}
	running := &session.RunningState{
		Meta:           meta,
		Status:         session.StatusRunning,
		Storage:        storageValue,
		CurrentRun:     run,
		CreationCommit: &commit,
		FailureAudit:   r.state.FailureAudit,
	}
	if err := r.deps.Repository.CompareAndSwapState(sessionLock, r.state.Revision, running); err != nil {
		return nil, err
	}
	return running, nil
}

// remaining 返回距离 deadline 的剩余时间；负值表示已超时。
func (r *runner) remaining(deadline time.Time) time.Duration {
	return deadline.Sub(r.deps.Clock.Now())
}

// candidatePlanFrom 把启动计划投影成 candidate 的持久化证据。
func candidatePlanFrom(p plan.Plan, index int) session.CandidatePlan {
	return provision.CandidatePlanFrom(p, index)
}

// startingMetadata 把 proc 的 metadata 摘要转换成持久化形状。
func startingMetadata(metadata plan.StartingMetadata) *session.StartingMetadata {
	return provision.StartingMetadataFromPlan(metadata)
}
