package lifecycle

import (
	"context"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// StopInput 是 `session stop` 的输入。
type StopInput struct {
	// Session 是显式 positional selector；nil 表示按 W2X_SESSION / attachment 解析。
	Session *string
}

// stopProof 是 stop 在副作用之前得到的证明结论。
type stopProof struct {
	// processMissing 表示记录的 main PID 已被证明消失，因此不需要（也不允许）再 signal。
	processMissing bool
}

// Stop 执行一次 `session stop`。
//
// 顺序固定：解析目标 → 取得 session 锁 → 读取最新 state → 按 lifecycle 决定动作 → 释放锁。
// running→stopped 的顺序是“只读所有权证明 → durable stopping + stop-proof checkpoint → 停止
// 进程/子孙 → 验证 identity gone → 清理 incarnation artifacts → 发布 stopped”。
func (u *UseCase) Stop(ctx context.Context, input StopInput) (Result, error) {
	operationID, err := u.deps.NewUUID()
	if err != nil {
		return Result{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Operation ID could not be generated", nil)
	}
	target, handle, warnings, err := u.resolveAndLock(input.Session, lock.OperationSessionStop, operationID)
	if err != nil {
		return Result{}, err
	}
	sessionID := target.State.Identity().ID
	result, stopErr := u.stopLocked(ctx, sessionID, operationID, handle)
	if stopErr != nil {
		return Result{}, u.releaseAfterFailure(handle, stopErr)
	}
	result.Warnings = append(warnings, result.Warnings...)
	u.releaseAfterSuccess(handle, &result)
	return result, nil
}

// stopLocked 在持锁状态下完成 stop。
//
// 重新读取 state 而不是直接使用 resolver 的快照：解析与取锁之间可能已有另一个 lifecycle mutation。
func (u *UseCase) stopLocked(
	ctx context.Context,
	sessionID string,
	operationID string,
	handle *lock.Handle,
) (Result, error) {
	state, err := u.requireState(sessionID)
	if err != nil {
		return Result{}, err
	}
	previous := state.Lifecycle()
	switch typed := state.(type) {
	case *session.StoppedState:
		// 幂等成功：不探测旧端口、不增加 revision、保留 storage/意图/attachments。
		return u.stoppedResult(typed, false, false, &previous, nil)
	case *session.RunningState:
		return u.stopRunning(ctx, typed, operationID, handle, &previous)
	case *session.StoppingState, *session.RecoveringStopState:
		warnings := []protocol.Warning{}
		stopped, err := u.convergeStoppingToStopped(ctx, handle, state, &warnings)
		if err != nil {
			return Result{}, err
		}
		if isCancelled(ctx) {
			return Result{}, cancelled(string(session.StatusStopped), false)
		}
		return u.stoppedResult(stopped, true, true, &previous, warnings)
	default:
		return Result{}, stopAdmissionError(state)
	}
}

// stopRunning 把 running Session 停到 stopped。
func (u *UseCase) stopRunning(
	ctx context.Context,
	running *session.RunningState,
	operationID string,
	handle *lock.Handle,
	previous *session.Status,
) (Result, error) {
	if running.CreationCommit != nil {
		return Result{}, creationCommitPendingError(running)
	}
	if running.ActiveRound != nil {
		// 这个判断与后面写 stopping 的 CAS 在同一个 session 锁临界区内完成：中间不存在
		// “检查时没有 Round、写入时已经有了”的窗口，因此 stop 不会把一个 open Round 指针静默丢弃。
		// 产品语义固定：active Round 必须先由 `record stop`/`record abort` 收敛，stop 不代替它们做
		// final cursor drain、pending 收敛或临时规则清理，也不停止 proxy。
		return Result{}, activeRoundBlockedError(running)
	}
	plan, err := u.prov.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
	if err != nil {
		return Result{}, withLifecycle(err, session.StatusRunning, false)
	}
	proof, err := u.proveStopOwnership(ctx, running, plan)
	// 身份采集也会响应取消；取消优先于其 fail-closed 证明错误，不改写成 ownership 失败。
	if isCancelled(ctx) {
		return Result{}, cancelled(string(session.StatusRunning), false)
	}
	if err != nil {
		return Result{}, err
	}
	stopping := &session.StoppingState{
		Meta:    u.nextMeta(running.Meta),
		Status:  session.StatusStopping,
		Storage: running.Storage,
		Operation: session.StopOperation{
			Kind:        "stop",
			OperationID: operationID,
			Stage:       session.StopProcessStopInvoked,
			TargetRun:   running.CurrentRun,
			Checkpoints: []session.StoppingStage{session.StopProofVerified, session.StopProcessStopInvoked},
		},
		Residuals:    []session.Residual{},
		FailureAudit: running.FailureAudit,
	}
	// 该 CAS 是“外部动作已经开始”的线性化点：它之前失败保持 running 且零副作用，之后失败只能
	// 进入 needs-recovery，不能伪装成 stopped。
	if err := u.cas(handle, running, stopping); err != nil {
		return Result{}, withLifecycle(err, session.StatusRunning, false)
	}
	warnings := []protocol.Warning{}
	stopped, err := u.runStopSteps(ctx, stopping, plan, proof.processMissing, handle, &warnings)
	if err != nil {
		return Result{}, err
	}
	if isCancelled(ctx) {
		return Result{}, cancelled(string(session.StatusStopped), false)
	}
	return u.stoppedResult(stopped, true, false, previous, warnings)
}

// convergeStoppingToStopped 从 stopping state 继续 stop 到 stopped。
//
// `start` 在发现上一次 stop 未收敛时复用它：先完成 stop，再从 stopped 启动。
// needs-recovery/origin:stop 允许回到 stopping —— 契约 §8 的“stop recovery 必须先回到自己的
// checkpoint 机器”，因此这里不重做更弱的证明，而是复用已落盘的 targetRun + checkpoints。
func (u *UseCase) convergeStoppingToStopped(
	ctx context.Context,
	handle *lock.Handle,
	state session.State,
	warnings *[]protocol.Warning,
) (*session.StoppedState, error) {
	switch typed := state.(type) {
	case *session.StoppingState:
		plan, err := u.stopPlan(typed)
		if err != nil {
			return nil, err
		}
		return u.runStopSteps(ctx, typed, plan, false, handle, warnings)
	case *session.RecoveringStopState:
		progressing := &session.StoppingState{
			Meta:         u.nextMeta(typed.Meta),
			Status:       session.StatusStopping,
			Storage:      typed.Storage,
			Operation:    typed.Operation,
			Residuals:    typed.Residuals,
			FailureAudit: typed.FailureAudit,
		}
		if err := u.cas(handle, typed, progressing); err != nil {
			return nil, err
		}
		plan, err := u.stopPlan(progressing)
		if err != nil {
			return nil, err
		}
		*warnings = append(*warnings, warning(WarningLifecycleRecovered,
			"The interrupted stop was resumed from its last checkpoint.", nil))
		return u.runStopSteps(ctx, progressing, plan, false, handle, warnings)
	default:
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Unexpected state for stop convergence", nil)
	}
}

// stopPlan 从 stopping state 的 targetRun 重建精确定位同一实例的启动计划。
func (u *UseCase) stopPlan(state *session.StoppingState) (plan.Plan, error) {
	return u.prov.PlanFromRun(state.ID, state.LaunchIntent, state.Operation.TargetRun)
}

// proveStopOwnership 在写任何 state 之前证明端口/进程归属。
//
// 顺序不能反：先把“记录的 main PID 是否仍存在”判掉，再要求 live composite proof。`w2 stop` 会删掉
// Starting metadata，进程死掉后 metadata 往往也已不在；先要求 metadata 就会把“进程已消失”误判成
// “从未证明过 ownership”，让一个已经死光的 Session 永远收敛不到 stopped。
func (u *UseCase) proveStopOwnership(
	ctx context.Context,
	running *session.RunningState,
	p plan.Plan,
) (stopProof, error) {
	target := running.CurrentRun
	switch u.deps.Identity.Compare(target.ProcessStartID, process.ObserveWithRetry(ctx, u.deps.Identity, target.APIPID, process.RetryOptions{Now: u.deps.Clock.Now, Wait: u.deps.IdentityWait}).Observation).Status {
	case process.ComparisonMissing:
		// 记录的 main PID 没了，端口却仍以本次 run 的 nonce 应答：这个 incarnation 还有活着的部分，
		// 必须在写 stopping/停其它资源之前 fail closed（拒绝代价是零副作用）。
		if client, err := u.deps.ControlClient(target.Proxy.Port); err == nil {
			probeCtx, cancel := context.WithTimeout(ctx, u.deps.Limits.ProbeTimeout)
			value, present, failure := client.IdentityValue(probeCtx, target.IdentityKey)
			cancel()
			if failure == nil && present && value == target.IdentityNonce {
				return stopProof{}, ownershipUnprovenError(running.ID, "PROCESS_GONE_IDENTITY_STILL_SERVED")
			}
		}
		return stopProof{processMissing: true}, nil
	case process.ComparisonSame:
		// 继续做完整证明。
	case process.ComparisonReused:
		return stopProof{}, ownershipUnprovenError(running.ID, "PID_REUSED")
	default:
		return stopProof{}, ownershipUnprovenError(running.ID, "PROCESS_IDENTITY_UNKNOWN")
	}
	client, err := u.deps.ControlClient(target.Proxy.Port)
	if err != nil {
		return stopProof{}, ownershipUnprovenError(running.ID, "CONTROL_CLIENT_UNAVAILABLE")
	}
	proofCtx, cancel := context.WithTimeout(ctx, u.deps.Limits.ProofDeadline)
	defer cancel()
	if _, failure := u.deps.Process.ProveOwnership(proofCtx, p, client); failure != nil {
		// control unreachable 时不做本机 fallback：proc.Stop 的证明链要求
		// control API 可用，因此这里也 fail closed，不猜 signal。
		return stopProof{}, ownershipUnprovenError(running.ID, failure.Reason)
	}
	return stopProof{}, nil
}

// runStopSteps 按追加式 checkpoint 推进停止动作。
//
// process-stop-invoked 只表示“可能已经执行”；恢复时先比较已记录的 birth identity，missing/reused
// 才算 gone，仍 live 就重新走 proc.Stop 的完整所有权证明。unknown 永远不当成 gone。
func (u *UseCase) runStopSteps(
	ctx context.Context,
	state *session.StoppingState,
	p plan.Plan,
	knownMissing bool,
	handle *lock.Handle,
	warnings *[]protocol.Warning,
) (*session.StoppedState, error) {
	workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), u.deps.Limits.StopDeadline)
	defer cancel()
	st := state
	// 恢复 checkpoint 也只证明主进程不在，不把失去 PPID 归属的子孙暗示成已退出。
	if hasStopCheckpoint(st, session.StopProcessGone) {
		*warnings = append(*warnings, warning(WarningProcessAlreadyGone, provision.ProcessAlreadyGoneMessage, nil))
	}

	if !hasStopCheckpoint(st, session.StopProcessGone) {
		missing := knownMissing
		if !missing {
			target := st.Operation.TargetRun
			switch u.deps.Identity.Compare(target.ProcessStartID, process.ObserveWithRetry(workCtx, u.deps.Identity, target.APIPID, process.RetryOptions{Now: u.deps.Clock.Now, Wait: u.deps.IdentityWait}).Observation).Status {
			case process.ComparisonMissing, process.ComparisonReused:
				// 记录的 root 已消失（reused 也说明旧进程不存在）；它的 descendant 失去可证明的
				// PPID 归属，只能等其自行退出，不得凭猜测 signal。
				missing = true
			}
		}
		if missing {
			*warnings = append(*warnings, warning(WarningProcessAlreadyGone, provision.ProcessAlreadyGoneMessage, nil))
			next, err := u.advanceStop(handle, st, session.StopProcessGone)
			if err != nil {
				return nil, err
			}
			st = next
		} else {
			if !hasStopCheckpoint(st, session.StopProcessStopInvoked) {
				next, err := u.advanceStop(handle, st, session.StopProcessStopInvoked)
				if err != nil {
					return nil, err
				}
				st = next
			}
			client, clientErr := u.deps.ControlClient(p.Port)
			if clientErr != nil {
				return nil, u.publishStopRecovery(handle, st,
					operational(CodeAPIIncompatible, "Local control client could not be created",
						protocol.Object{"reasonCode": "CONTROL_CLIENT_FAILED"}),
					[]session.Residual{{Kind: session.ResidualProcess, ReasonCode: "control-client-unavailable"}})
			}
			result, stopErr := u.deps.Process.Stop(workCtx, p, client)
			switch {
			case stopErr != nil:
				return nil, u.publishStopRecovery(handle, st, stopErr,
					[]session.Residual{{Kind: session.ResidualProcess, ReasonCode: "stop-command-failed"}})
			case !result.Proven:
				return nil, u.publishStopRecovery(handle, st,
					operational(CodeOwnershipUnproven,
						"Whistle ownership could not be proven while stopping",
						protocol.Object{"sessionId": st.ID}),
					ownershipResiduals(result))
			case !result.Complete:
				return nil, u.publishStopRecovery(handle, st,
					operational(CodeStopIncomplete,
						"Session stop could not prove that all owned processes and artifacts are gone",
						protocol.Object{"sessionId": st.ID}),
					stopResiduals(result))
			}
			// proc.Stop 只有在快照内已证明子孙与主进程确认退出、owned artifacts 已删除时才 Complete；
			// 这里一次补齐两项已验证事实，避免为同一次 effect 再写两个中间态。
			next, err := u.advanceStop(handle, st, session.StopSidecarsStopped, session.StopProcessGone)
			if err != nil {
				return nil, err
			}
			st = next
		}
	}

	if !hasStopCheckpoint(st, session.StopIdentityGone) {
		target := st.Operation.TargetRun
		if client, err := u.deps.ControlClient(target.Proxy.Port); err == nil {
			probeCtx, probeCancel := context.WithTimeout(workCtx, u.deps.Limits.ProbeTimeout)
			value, present, failure := client.IdentityValue(probeCtx, target.IdentityKey)
			probeCancel()
			switch {
			case failure == nil && present && value == target.IdentityNonce:
				return nil, u.publishStopRecovery(handle, st,
					operational(CodeStopIncomplete,
						"The old identity nonce is still served after the process stopped",
						protocol.Object{"sessionId": st.ID}),
					[]session.Residual{{Kind: session.ResidualProcess, ReasonCode: "instance-still-serving"}})
			case failure == nil && present && value != target.IdentityNonce:
				// 端口已被另一个 identity 占用：旧 incarnation 确实消失，但不能触碰新 listener。
				*warnings = append(*warnings, warning(WarningPortReused,
					"The old proxy port is now served by another instance.",
					protocol.Object{"port": target.Proxy.Port}))
			}
		}
		// control 不可达说明端口已关闭，同样视为旧 identity gone。
		next, err := u.advanceStop(handle, st, session.StopIdentityGone)
		if err != nil {
			return nil, err
		}
		st = next
	}

	if !hasStopCheckpoint(st, session.StopArtifactsCleaned) {
		if residuals := u.cleanRuntimeArtifacts(p); len(residuals) > 0 {
			return nil, u.publishStopRecovery(handle, st,
				operational(CodeStopIncomplete, "Runtime artifact cleanup is incomplete",
					protocol.Object{"sessionId": st.ID}),
				residuals)
		}
		next, err := u.advanceStop(handle, st, session.StopArtifactsCleaned)
		if err != nil {
			return nil, err
		}
		st = next
	}

	// artifacts-cleaned 已持久化，直接发布终态；旧 publishing-stopped 仍可从同一入口恢复。
	return u.publishStopped(handle, st)
}

// cleanRuntimeArtifacts 删除本 incarnation 的 runtime artifacts，保留 Whistle storage。
func (u *UseCase) cleanRuntimeArtifacts(p plan.Plan) []session.Residual {
	residuals := []session.Residual{}
	legacy, err := u.deps.Process.LegacyMetadataPresent(p)
	switch {
	case err != nil:
		residuals = append(residuals, provision.ArtifactResidual(session.ResidualStartingMetadata,
			"LEGACY_METADATA_UNREADABLE", &p.LegacyMetadataFallbackFile))
	case legacy:
		// legacy fallback 只允许保持 absent；出现时无法证明归属，也不归 w2x 删除。
		residuals = append(residuals, provision.ArtifactResidual(session.ResidualStartingMetadata,
			"LEGACY_METADATA_PRESENT", &p.LegacyMetadataFallbackFile))
	}
	artifacts := []struct {
		kind session.ResidualKind
		path string
	}{
		{session.ResidualConfig, p.ConfigPath},
		{session.ResidualStartingError, p.ErrorFile},
		{session.ResidualStartingMetadata, p.MetadataFile},
	}
	removals := proc.RemoveOwnedFiles(p.ConfigPath, p.ErrorFile, p.MetadataFile)
	for i, artifact := range artifacts {
		removal := removals[i]
		if removal.Status == proc.RemovalRemoved || removal.Status == proc.RemovalAbsent {
			continue
		}
		path := artifact.path
		residuals = append(residuals, session.Residual{
			Kind: artifact.kind, ReasonCode: removal.Reason, Path: &path,
		})
	}
	return provision.CapResiduals(residuals)
}

// advanceStop 在一次 CAS 中追加同批已验证的 stop checkpoints，旧 checkpoint 组合仍按追加式恢复。
func (u *UseCase) advanceStop(
	handle *lock.Handle,
	st *session.StoppingState,
	stages ...session.StoppingStage,
) (*session.StoppingState, error) {
	checkpoints := append([]session.StoppingStage(nil), st.Operation.Checkpoints...)
	for _, stage := range stages {
		if !hasStopCheckpoint(st, stage) {
			checkpoints = append(checkpoints, stage)
		}
	}
	if len(checkpoints) == len(st.Operation.Checkpoints) {
		return st, nil
	}
	next := &session.StoppingState{
		Meta:    u.nextMeta(st.Meta),
		Status:  session.StatusStopping,
		Storage: st.Storage,
		Operation: session.StopOperation{
			Kind:        st.Operation.Kind,
			OperationID: st.Operation.OperationID,
			Stage:       checkpoints[len(checkpoints)-1],
			TargetRun:   st.Operation.TargetRun,
			Checkpoints: checkpoints,
		},
		Residuals:    st.Residuals,
		FailureAudit: st.FailureAudit,
	}
	if err := u.cas(handle, st, next); err != nil {
		return nil, err
	}
	return next, nil
}

// publishStopped 发布 stopped state。
//
// lastRun 与 resources 必须能由 targetRun 精确推导：stopped 不再保留 nonce/PID，只留下再次 start
// 与安全清理所需的不可变事实。
func (u *UseCase) publishStopped(handle *lock.Handle, st *session.StoppingState) (*session.StoppedState, error) {
	run := st.Operation.TargetRun
	stopped := &session.StoppedState{
		Meta:    u.nextMeta(st.Meta),
		Status:  session.StatusStopped,
		Storage: st.Storage,
		LastRun: session.LastRun{
			IncarnationID:  run.IncarnationID,
			Storage:        run.Storage.LogicalStorage,
			WhistleVersion: run.WhistleVersion,
			BindHost:       run.Proxy.BindHost,
			Port:           run.Proxy.Port,
			LanURLs:        run.Proxy.LanURLs,
			StartedAt:      run.StartedAt,
			StoppedAt:      maxStamp(u.now(), st.UpdatedAt),
		},
		Resources:    session.StoppedResourcesFromRun(run),
		FailureAudit: st.FailureAudit,
	}
	if err := u.cas(handle, st, stopped); err != nil {
		return nil, err
	}
	return stopped, nil
}

// publishStopRecovery 把无法收敛的 stop 收敛成 needs-recovery/origin:stop。
func (u *UseCase) publishStopRecovery(
	handle *lock.Handle,
	st *session.StoppingState,
	cause error,
	residuals []session.Residual,
) error {
	pe := protocol.FromError(cause)
	if pe == nil {
		pe = protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
	}
	recovery := &session.RecoveringStopState{
		Meta:         u.nextMeta(st.Meta),
		Status:       session.StatusNeedsRecovery,
		Origin:       session.RecoveryOriginStop,
		Storage:      st.Storage,
		Operation:    st.Operation,
		PriorError:   provision.PriorErrorFrom(pe),
		Residuals:    provision.CapResiduals(residuals),
		FailureAudit: appendAudit(st.FailureAudit, pe.Code, string(st.Operation.Stage), u.now()),
	}
	if err := u.cas(handle, st, recovery); err != nil {
		return err
	}
	return operational(CodeStopIncomplete,
		"Session stop requires recovery before another lifecycle mutation",
		protocol.Object{
			"sessionId":          st.ID,
			"resultingLifecycle": string(session.StatusNeedsRecovery),
			"recoveryRequired":   true,
			"priorError":         protocol.Object{"code": pe.Code, "message": pe.Message},
			"residuals":          provision.ResidualDetails(recovery.Residuals),
		})
}

// stoppedResult 构造 stopped 的成功结果。
func (u *UseCase) stoppedResult(
	state *session.StoppedState,
	changed bool,
	recovered bool,
	previous *session.Status,
	warnings []protocol.Warning,
) (Result, error) {
	path, err := u.statePath(state.ID)
	if err != nil {
		return Result{}, err
	}
	if warnings == nil {
		warnings = []protocol.Warning{}
	}
	return Result{
		State:             state,
		StatePath:         path,
		Changed:           changed,
		Recovered:         recovered,
		PreviousLifecycle: previous,
		Warnings:          warnings,
	}, nil
}

// hasStopCheckpoint 判断某个 checkpoint 是否已经记录。
func hasStopCheckpoint(state *session.StoppingState, stage session.StoppingStage) bool {
	for _, checkpoint := range state.Operation.Checkpoints {
		if checkpoint == stage {
			return true
		}
	}
	return false
}

// stopResiduals 把 proc 的 residual 映射成 durable residual；空列表时给出稳定兜底。
func stopResiduals(result proc.StopResult) []session.Residual {
	mapped := provision.MapProcResiduals(result.Residuals)
	if len(mapped) == 0 {
		mapped = []session.Residual{{Kind: session.ResidualProcess, ReasonCode: "stop-incomplete"}}
	}
	return mapped
}

// ownershipResiduals 构造“证明不成立”的 residual。
func ownershipResiduals(result proc.StopResult) []session.Residual {
	if result.MainPID > 0 {
		return []session.Residual{provision.ProcessResidual(result.MainPID, "ownership-unproven")}
	}
	return []session.Residual{{Kind: session.ResidualProcess, ReasonCode: "ownership-unproven"}}
}

// appendAudit 追加一条有界失败审计。
func appendAudit(audit []session.FailureAuditEntry, code, stage, occurredAt string) []session.FailureAuditEntry {
	next := append(append([]session.FailureAuditEntry(nil), audit...), session.FailureAuditEntry{
		Code: code, Stage: stage, OccurredAt: occurredAt,
	})
	if len(next) > session.MaxFailureAuditEntries {
		next = next[len(next)-session.MaxFailureAuditEntries:]
	}
	return next
}
