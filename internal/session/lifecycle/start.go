package lifecycle

import (
	"context"
	"strconv"
	"time"

	"w2x/internal/config/materialize"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/plan"
)

// StartInput 是 `session start` 的输入。
type StartInput struct {
	// Session 是显式 positional selector；nil 表示按 W2X_SESSION / attachment 解析。
	Session *string
	// Port 是 --port 原文；空串且 PortProvided 为 false 表示优先复用上次端口、不可用时自动分配。
	Port string
	// PortProvided 表示调用方显式给了 --port（即使值为空串）。
	//
	// `--port=` 产生的空串必须按非法输入处理，不能被当成“没给端口”。
	PortProvided bool
	// RebuildRules 表示 `--rebuild-rules`：用 local canonical revision 覆盖 drift 的 managed list。
	//
	// 它是 stopped Session 的显式授权入口；running Session 必须改用 `rules rebuild`，因此这里不发
	// 起任何“修复 running 规则”的隐式动作。
	RebuildRules bool
}

// Start 执行一次 `session start`。
//
// 顺序固定：输入预检（端口语法）→ 解析目标 → 取得 session 锁 → 读取最新 state → 按 lifecycle
// 决定是否需要先收敛旧操作 → stopped→starting→running 或 running 的幂等健康确认。
func (u *UseCase) Start(ctx context.Context, input StartInput) (Result, error) {
	requestedPort, err := parsePort(input.Port, input.PortProvided)
	if err != nil {
		return Result{}, err
	}
	operationID, err := u.deps.NewUUID()
	if err != nil {
		return Result{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Operation ID could not be generated", nil)
	}
	target, handle, warnings, err := u.resolveAndLock(input.Session, lock.OperationSessionStart, operationID)
	if err != nil {
		return Result{}, err
	}
	sessionID := target.State.Identity().ID
	result, startErr := u.startLocked(ctx, sessionID, operationID, requestedPort, input.RebuildRules, handle)
	if startErr != nil {
		return Result{}, u.releaseAfterFailure(handle, startErr)
	}
	result.Warnings = append(warnings, result.Warnings...)
	u.releaseAfterSuccess(handle, &result)
	return result, nil
}

// parsePort 解析 canonical 十进制端口。
//
// provided 为 true 时空串是显式非法输入，交给 DecimalUsageError 返回 SESSION_PORT_INVALID，
// 不能复用“空串表示未指定”的默认语义。
func parsePort(raw string, provided bool) (*int, error) {
	if raw == "" && provided {
		return nil, provision.DecimalUsageError(CodePortInvalid,
			"Port must be a decimal integer between 1 and 65535", raw, 1, 65535)
	}
	value, failure := provision.ParseDecimal(raw, 1, 65535, CodePortInvalid,
		"Port must be a decimal integer between 1 and 65535")
	if failure != nil {
		return nil, failure
	}
	return value, nil
}

// startLocked 在持锁状态下完成 start。
func (u *UseCase) startLocked(
	ctx context.Context,
	sessionID string,
	operationID string,
	requestedPort *int,
	rebuildRules bool,
	handle *lock.Handle,
) (Result, error) {
	state, err := u.requireState(sessionID)
	if err != nil {
		return Result{}, err
	}
	previous := state.Lifecycle()
	warnings := []protocol.Warning{}
	recovered := false

	var stopped *session.StoppedState
	switch typed := state.(type) {
	case *session.RunningState:
		return u.ensureRunning(ctx, typed, requestedPort, rebuildRules, &previous)
	case *session.StoppedState:
		stopped = typed
	case *session.StoppingState, *session.RecoveringStopState:
		// 上一次 stop 未收敛：先完成它，再从 stopped 启动。
		stopped, err = u.convergeStoppingToStopped(ctx, handle, state, &warnings)
		if err != nil {
			return Result{}, err
		}
		recovered = true
	case *session.StartingState, *session.RecoveringStartState:
		// 上一次 start 未收敛：回滚它的 candidate 到 stopped（不删除 storage），再重新启动。
		// 不尝试“candidate 已完整健康则 promote running”：那需要信任一份可能已经过期的
		// preflight 观察，回滚+重启的代价只是一次 spawn，换来的是本轮 preflight 的真实证据。
		stopped, err = u.convergeStartingToStopped(ctx, handle, state)
		if err != nil {
			return Result{}, err
		}
		recovered = true
	default:
		return Result{}, startAdmissionError(state)
	}

	running, warnings, err := u.startStopped(ctx, stopped, operationID, requestedPort, rebuildRules, handle, warnings)
	if err != nil {
		return Result{}, err
	}
	if recovered {
		warnings = append(warnings, warning(WarningLifecycleRecovered,
			"The interrupted lifecycle operation was converged before restarting the session.", nil))
	}
	path, err := u.statePath(running.ID)
	if err != nil {
		return Result{}, err
	}
	if warnings == nil {
		warnings = []protocol.Warning{}
	}
	return Result{
		State:             running,
		StatePath:         path,
		Changed:           true,
		Recovered:         recovered,
		PreviousLifecycle: &previous,
		Warnings:          warnings,
	}, nil
}

// ensureRunning 对 running Session 做幂等确认。
//
// 它只探测、不修复：unreachable/identity mismatch/drift 都返回 SESSION_RUNNING_UNHEALTHY，由 Agent
// 决定先 stop 再 start；绝不偷偷重启或旋转 nonce。
func (u *UseCase) ensureRunning(
	ctx context.Context,
	running *session.RunningState,
	requestedPort *int,
	rebuildRules bool,
	previous *session.Status,
) (Result, error) {
	if running.CreationCommit != nil {
		return Result{}, creationCommitPendingError(running)
	}
	if rebuildRules {
		// running Session 的规则修复入口是 `rules rebuild`：借 start flag 绕过 mutation/recovery 流程会
		// 让“谁在什么锁下改了 running 配置”失去唯一答案。
		return Result{}, operational(CodeRebuildRulesRequiresStopped,
			"--rebuild-rules is only valid for a stopped session",
			protocol.Object{
				"sessionId":          running.ID,
				"resultingLifecycle": string(session.StatusRunning),
				"recoveryRequired":   false,
			}).WithHints(protocol.Hint{
			Code:    "SESSION_RUNNING_RULES_REBUILD",
			Kind:    protocol.HintRecovery,
			Message: "Use `w2x rules rebuild` for a running session, or stop the session before using --rebuild-rules.",
		})
	}
	if requestedPort != nil && *requestedPort != running.CurrentRun.Proxy.Port {
		return Result{}, operational(CodePortChangeRequiresStop,
			"Changing a running session port requires stop followed by start",
			protocol.Object{
				"sessionId":          running.ID,
				"currentPort":        running.CurrentRun.Proxy.Port,
				"requestedPort":      *requestedPort,
				"resultingLifecycle": string(session.StatusRunning),
				"recoveryRequired":   false,
			}).WithHints(stopSessionHint(running.ID), startAgainHint(running.ID, *requestedPort))
	}
	p, err := u.prov.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
	if err != nil {
		return Result{}, err
	}
	health, err := u.probeRunning(ctx, running, p)
	if err != nil {
		return Result{}, err
	}
	path, err := u.statePath(running.ID)
	if err != nil {
		return Result{}, err
	}
	return Result{
		State:             running,
		StatePath:         path,
		Changed:           false,
		Recovered:         false,
		PreviousLifecycle: previous,
		Warnings:          []protocol.Warning{},
		Health:            health,
	}, nil
}

// startStopped 把 stopped Session 启动到 running。
//
// 自动端口最多尝试 3 个 candidate，共享 30 秒启动预算；每次碰撞都先把该 candidate 回滚到
// stopped（保留 storage），再用新的 candidateId/nonce/端口发布新的 starting。
func (u *UseCase) startStopped(
	ctx context.Context,
	stopped *session.StoppedState,
	operationID string,
	explicitPort *int,
	rebuildRules bool,
	handle *lock.Handle,
	warnings []protocol.Warning,
) (*session.RunningState, []protocol.Warning, error) {
	installation, err := u.prov.Installation(ctx)
	if err != nil {
		return nil, warnings, withLifecycle(err, session.StatusStopped, false)
	}
	if installation.WhistleDataBase != stopped.Storage.WhistleDataBase ||
		installation.WhistleDataRoot != stopped.Storage.WhistleDataRoot ||
		installation.CustomDirsRoot != stopped.Storage.CustomDirsRoot {
		// data root 属于不可变身份：不一致时保持 stopped，不写 starting、不 spawn、不迁移。
		return nil, warnings, withLifecycle(operational(CodeStorageRootUnavailable,
			"Current Whistle installation does not match the session's immutable storage roots",
			protocol.Object{"sessionId": stopped.ID}), session.StatusStopped, false)
	}
	if installation.Version != stopped.LastRun.WhistleVersion ||
		installation.PackageRoot != stopped.Resources.Installation.PackageRoot {
		warnings = append(warnings, warning(WarningInstallationChanged,
			"Session restarted with a different Whistle installation.",
			protocol.Object{
				"previousVersion": stopped.LastRun.WhistleVersion,
				"version":         installation.Version,
			}))
	}
	incarnationID, err := u.deps.NewUUID()
	if err != nil {
		return nil, warnings, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session incarnation could not be generated", nil)
	}
	deadline := u.deps.Clock.Now().Add(u.deps.Limits.StartDeadline)
	current := stopped
	portChanged := false
	collisions := 0
	var cause error

	for attempt := 0; attempt < session.MaxCandidateCount; attempt++ {
		if explicitPort != nil && attempt > 0 {
			// 显式端口只有一个 candidate：冲突必须报错，不能自动替换。
			break
		}
		if isCancelled(ctx) {
			return nil, warnings, cancelled(string(session.StatusStopped), false)
		}
		if !u.deps.Clock.Now().Before(deadline) {
			cause = operational(CodeStartTimeout,
				"Whistle did not become ready before the startup deadline", nil)
			break
		}
		port, portErr := u.chooseStartPort(current, explicitPort, attempt)
		if portErr != nil {
			cause = portErr
			break
		}
		if port != current.LastRun.Port && !portChanged {
			warnings = append(warnings, warning(WarningPortChanged,
				"The previous proxy port was unavailable; a new port was allocated.",
				protocol.Object{"previousPort": current.LastRun.Port, "port": port}))
			portChanged = true
		}
		p, planErr := u.prov.PlanForRestart(stopped.ID, stopped.LaunchIntent, stopped.Storage, installation, port)
		if planErr != nil {
			cause = withLifecycle(planErr, session.StatusStopped, false)
			break
		}
		if artifactErr := u.prov.CheckRestartArtifactsAbsent(p); artifactErr != nil {
			cause = withLifecycle(artifactErr, session.StatusStopped, false)
			break
		}
		starting := &session.StartingState{
			Meta:    u.nextMeta(current.Meta),
			Status:  session.StatusStarting,
			Storage: current.Storage,
			LastRun: current.LastRun,
			Operation: session.StartOperation{
				Kind:          "start",
				OperationID:   operationID,
				IncarnationID: incarnationID,
				Stage:         session.StageCandidatePlanned,
			},
			Candidate: session.CandidateAttempt{
				Stage:      session.CandidateStagePlanned,
				Plan:       provision.CandidatePlanFrom(p, attempt),
				PreparedAt: u.now(),
			},
			RetiredCandidates: []session.RetiredCandidate{},
			FailureAudit:      current.FailureAudit,
		}
		// 该 CAS 是“config 写入/spawn 之前必须持久化完整 candidate 计划”的屏障。
		if casErr := u.cas(handle, current, starting); casErr != nil {
			return nil, warnings, withLifecycle(casErr, session.StatusStopped, false)
		}

		candidateCtx, cancel := context.WithTimeout(ctx, deadline.Sub(u.deps.Clock.Now()))
		outcome, launchErr := u.launchCandidate(candidateCtx, handle, starting, p, attempt, deadline)
		cancel()
		if launchErr != nil {
			if provision.IsLocal(launchErr) {
				// 发生在“state 写入”边界：保留现场，稍后 `session start` 会按 starting 回滚它。
				return nil, warnings, withLifecycle(launchErr, session.StatusStarting, true)
			}
			if _, ok := provision.AsCollision(launchErr); ok {
				if explicitPort == nil {
					collisions++
					collisionCause := operational(CodePortInUse,
						"A candidate port was taken before ownership was established",
						protocol.Object{"port": port, "reasonCode": "PORT_COLLISION"})
					cleaned, rollbackErr := u.rollbackStarting(ctx, handle, starting, collisionCause)
					if rollbackErr != nil {
						return nil, warnings, rollbackErr
					}
					current = cleaned
					cause = launchErr
					continue
				}
				// 显式端口只有一次机会：碰撞必须报 SESSION_PORT_IN_USE，且用同一个 cause 回滚，
				// 这样清理不完整时的 priorError 也是可行动的端口事实而不是内部错误。
				portCause := operational(CodePortInUse,
					"The requested port is served by another instance",
					protocol.Object{"port": port, "reasonCode": "PORT_COLLISION"})
				if _, rollbackErr := u.rollbackStarting(ctx, handle, starting, portCause); rollbackErr != nil {
					return nil, warnings, rollbackErr
				}
				return nil, warnings, withLifecycle(portCause, session.StatusStopped, false)
			}
			cleaned, rollbackErr := u.rollbackStarting(ctx, handle, starting, launchErr)
			if rollbackErr != nil {
				return nil, warnings, rollbackErr
			}
			_ = cleaned
			if isCancelled(ctx) {
				return nil, warnings, cancelled(string(session.StatusStopped), false)
			}
			return nil, warnings, startFailedError(launchErr)
		}
		if isCancelled(ctx) {
			// 取消不能把半成品留成 running：按同一回滚路径收敛到 stopped，再报告取消。
			if _, rollbackErr := u.rollbackStarting(context.WithoutCancel(ctx), handle, starting,
				operational(CodeCancelled, "Command was cancelled during startup", nil)); rollbackErr != nil {
				return nil, warnings, rollbackErr
			}
			return nil, warnings, cancelled(string(session.StatusStopped), false)
		}
		if outcome.ConfigRetained {
			warnings = append(warnings, warning(WarningTempConfigRetained,
				"The session is running, but its generated Whistle config could not be removed.",
				protocol.Object{"reasonCode": "ARTIFACT_REMOVE_FAILED"}))
		}
		// managed lists 的收敛必须发生在 running 发布之前：running 是“规则已生效”的承诺，先发布再
		// 物化会让 Agent 拿到一个 healthy 但最早流量不受 canonical rules 约束的 Session。
		if rulesErr := u.reconcileRules(ctx, handle, starting, p.Port, operationID, rebuildRules); rulesErr != nil {
			if _, rollbackErr := u.rollbackStarting(context.WithoutCancel(ctx), handle, starting, rulesErr); rollbackErr != nil {
				return nil, warnings, rollbackErr
			}
			// 保留原始 code（例如 SESSION_ENV_ARTIFACT_DRIFT）：Agent 需要区分“规则 drift”和
			// “Whistle 起不来”，两者都回到 stopped。
			return nil, warnings, withLifecycle(rulesErr, session.StatusStopped, false)
		}
		running, publishErr := u.publishRunning(handle, starting, p, outcome.Candidate.Preflight, explicitPort)
		if publishErr != nil {
			// 该 CAS 失败意味着 running 可能已经提交（写入方无法区分）；保留现场，由下一次 start
			// 按 state 收敛，而不是回退成 stopped。
			return nil, warnings, withLifecycle(publishErr, session.StatusStarting, true)
		}
		return running, warnings, nil
	}

	if cause == nil {
		cause = operational(CodeStartTimeout,
			"Whistle did not become ready before the startup deadline", nil)
	}
	if collisions > 0 && explicitPort == nil {
		return nil, warnings, withLifecycle(operational(CodePortAllocationFailed,
			"Unable to allocate a Whistle port that stays available through startup",
			protocol.Object{"attempts": collisions}), session.StatusStopped, false)
	}
	return nil, warnings, withLifecycle(cause, session.StatusStopped, false)
}

// launchCandidate 在已发布 starting/planned 之后执行 spawn 与 preflight。
func (u *UseCase) launchCandidate(
	ctx context.Context,
	handle *lock.Handle,
	starting *session.StartingState,
	p plan.Plan,
	index int,
	deadline time.Time,
) (provision.LaunchOutcome, error) {
	planned := starting.Candidate
	return u.prov.Launch(ctx, provision.LaunchOptions{
		Plan:     p,
		Index:    index,
		Deadline: deadline,
		Planned:  &planned,
		Persist: func(stage session.CandidateStage, attempt *session.CandidateAttempt) error {
			next := &session.StartingState{
				Meta:    u.nextMeta(starting.Meta),
				Status:  session.StatusStarting,
				Storage: starting.Storage,
				LastRun: starting.LastRun,
				Operation: session.StartOperation{
					Kind:          starting.Operation.Kind,
					OperationID:   starting.Operation.OperationID,
					IncarnationID: starting.Operation.IncarnationID,
					Stage:         session.CreationStage(stage),
				},
				Candidate:         *attempt,
				RetiredCandidates: starting.RetiredCandidates,
				FailureAudit:      starting.FailureAudit,
			}
			if err := u.cas(handle, starting, next); err != nil {
				return err
			}
			*starting = *next
			return nil
		},
	})
}

// reconcileRules 在 candidate preflight 之后收敛 managed lists。
//
// 普通 start 只接受两种可证明的 known pending 事实（旧 materialized 渲染或 latest desired 渲染），
// 第三种正文是 external drift；`--rebuild-rules` 是覆盖 drift 的唯一显式授权，且只重写 drift 项。
func (u *UseCase) reconcileRules(
	ctx context.Context,
	handle *lock.Handle,
	starting *session.StartingState,
	port int,
	operationID string,
	rebuildRules bool,
) error {
	input := materialize.Input{
		SessionID:   starting.ID,
		Port:        port,
		OperationID: operationID,
		Lock:        handle,
	}
	if rebuildRules {
		_, err := u.deps.Rules.Rebuild(ctx, input)
		return err
	}
	return u.deps.Rules.ReconcileStart(ctx, input)
}

// chooseStartPort 选择本次 candidate 的端口。
//
// 未显式指定时先试上次端口；只有探测确认可用才复用，否则分配新端口并给出 warning。第 2 个及之后
// 的 candidate 直接分配新端口（上一个端口已证明在 milestone 前被占用）。
func (u *UseCase) chooseStartPort(
	stopped *session.StoppedState,
	explicitPort *int,
	attempt int,
) (int, error) {
	if explicitPort != nil {
		available, err := u.prov.IsPortAvailable(*explicitPort)
		if err != nil {
			return 0, operational(CodePortProbeFailed, "Whistle port could not be probed",
				protocol.Object{"port": *explicitPort})
		}
		if !available {
			return 0, operational(CodePortInUse, "The requested port is already in use",
				protocol.Object{"port": *explicitPort})
		}
		return *explicitPort, nil
	}
	if attempt == 0 {
		available, err := u.prov.IsPortAvailable(stopped.LastRun.Port)
		if err != nil {
			return 0, operational(CodePortProbeFailed, "Whistle port could not be probed",
				protocol.Object{"port": stopped.LastRun.Port})
		}
		if available {
			return stopped.LastRun.Port, nil
		}
	}
	port, err := u.prov.AllocatePort()
	if err != nil {
		return 0, operational(CodePortAllocationFailed, "Unable to allocate a Whistle port",
			protocol.Object{"candidateIndex": attempt})
	}
	return port, nil
}

// publishRunning 用单次 CAS 把 starting 推进到 running。
func (u *UseCase) publishRunning(
	handle *lock.Handle,
	starting *session.StartingState,
	p plan.Plan,
	preflight *session.VerifiedPreflight,
	explicitPort *int,
) (*session.RunningState, error) {
	if preflight == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Verified candidate evidence is missing", nil)
	}
	run := session.CurrentRun{
		IncarnationID:    starting.Operation.IncarnationID,
		AttemptID:        starting.Operation.OperationID,
		CandidateID:      starting.Candidate.Plan.CandidateID,
		RequestedPort:    explicitPort,
		Storage:          starting.Storage,
		Installation:     starting.Candidate.Plan.Installation,
		ChildEnvironment: starting.Candidate.Plan.ChildEnvironment,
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
			LanURLs:    u.deps.LanURLs(p.Port),
			ObservedAt: preflight.ObservedAt,
		},
		StartedAt: preflight.ObservedAt,
	}
	running := &session.RunningState{
		Meta:           u.nextMeta(starting.Meta),
		Status:         session.StatusRunning,
		Storage:        starting.Storage,
		CurrentRun:     run,
		CreationCommit: nil,
		FailureAudit:   starting.FailureAudit,
	}
	if err := u.cas(handle, starting, running); err != nil {
		return nil, err
	}
	return running, nil
}

// rollbackStarting 在独立回滚预算内清理本次 candidate 并回到 stopped。
//
// 与 `session new` 共用 provision.Cleanup，但 RemoveStorage=false：Whistle storage 是跨 stop/start
// 复用的不可变资源，start 回滚永远不得删除它。
func (u *UseCase) rollbackStarting(
	ctx context.Context,
	handle *lock.Handle,
	starting *session.StartingState,
	cause error,
) (*session.StoppedState, error) {
	p, err := u.prov.RebuildPlan(starting.ID, starting.LaunchIntent, starting.Candidate.Plan)
	if err != nil {
		return nil, withLifecycle(err, session.StatusStarting, true)
	}
	state := starting
	outcome, cleanupErr := u.prov.Cleanup(ctx, provision.CleanupOptions{
		Plan:          p,
		RemoveStorage: false,
		MilestoneEstablished: func() bool {
			switch state.Candidate.Stage {
			case session.CandidateStageSpawnObserved, session.CandidateStagePreflight:
				return true
			default:
				return false
			}
		},
		PersistStep: func(step session.CandidateCleanupStep) error {
			candidate := state.Candidate
			for _, existing := range candidate.Cleanup {
				if existing == step {
					return nil
				}
			}
			updated := candidate
			updated.Cleanup = append(append([]session.CandidateCleanupStep(nil), candidate.Cleanup...), step)
			next := &session.StartingState{
				Meta:              u.nextMeta(state.Meta),
				Status:            session.StatusStarting,
				Storage:           state.Storage,
				LastRun:           state.LastRun,
				Operation:         state.Operation,
				Candidate:         updated,
				RetiredCandidates: state.RetiredCandidates,
				FailureAudit:      state.FailureAudit,
			}
			if err := u.cas(handle, state, next); err != nil {
				return err
			}
			state = next
			return nil
		},
	})
	if cleanupErr != nil {
		return nil, withLifecycle(cleanupErr, session.StatusStarting, true)
	}
	pe := protocol.FromError(cause)
	if pe == nil {
		pe = protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
	}
	if !outcome.Complete {
		return nil, u.publishStartRecovery(handle, state, pe, outcome.Residuals)
	}
	stopped := &session.StoppedState{
		Meta:    u.nextMeta(state.Meta),
		Status:  session.StatusStopped,
		Storage: state.Storage,
		LastRun: state.LastRun,
		// 回滚统一发布由当前 durable candidate 可证明的模板：普通失败与 crash recovery 不能生成
		// 两种无法由 state invariant 区分的结果。
		Resources:    session.StoppedResourcesFromPlan(state.Operation.OperationID, state.Candidate.Plan),
		FailureAudit: appendAudit(state.FailureAudit, pe.Code, string(state.Operation.Stage), u.now()),
	}
	if err := u.cas(handle, state, stopped); err != nil {
		return nil, err
	}
	return stopped, nil
}

// publishStartRecovery 把回滚不完整的 start 收敛成 needs-recovery/origin:start。
func (u *UseCase) publishStartRecovery(
	handle *lock.Handle,
	starting *session.StartingState,
	pe *protocol.Error,
	residuals []session.Residual,
) error {
	recovery := &session.RecoveringStartState{
		Meta:              u.nextMeta(starting.Meta),
		Status:            session.StatusNeedsRecovery,
		Origin:            session.RecoveryOriginStart,
		Storage:           starting.Storage,
		LastRun:           starting.LastRun,
		Operation:         starting.Operation,
		Candidate:         starting.Candidate,
		RetiredCandidates: starting.RetiredCandidates,
		PriorError:        provision.PriorErrorFrom(pe),
		Residuals:         provision.CapResiduals(residuals),
		FailureAudit:      appendAudit(starting.FailureAudit, pe.Code, string(starting.Operation.Stage), u.now()),
	}
	if err := u.cas(handle, starting, recovery); err != nil {
		return err
	}
	return operational(CodeStartRollbackIncomplete,
		"Session start failed and its candidate could not be cleaned up; retry `session start` to converge it",
		protocol.Object{
			"sessionId":          starting.ID,
			"resultingLifecycle": string(session.StatusNeedsRecovery),
			"recoveryRequired":   true,
			"priorError":         protocol.Object{"code": pe.Code, "message": pe.Message},
			"residuals":          provision.ResidualDetails(recovery.Residuals),
		})
}

// convergeStartingToStopped 把中断的 start 收敛到 stopped（回滚 candidate，保留 storage）。
func (u *UseCase) convergeStartingToStopped(
	ctx context.Context,
	handle *lock.Handle,
	state session.State,
) (*session.StoppedState, error) {
	cause := operational(CodeStartRecoveryIncomplete,
		"Interrupted session start was rolled back before retrying", nil)
	switch typed := state.(type) {
	case *session.StartingState:
		return u.rollbackStarting(ctx, handle, typed, cause)
	case *session.RecoveringStartState:
		starting := &session.StartingState{
			Meta:              u.nextMeta(typed.Meta),
			Status:            session.StatusStarting,
			Storage:           typed.Storage,
			LastRun:           typed.LastRun,
			Operation:         typed.Operation,
			Candidate:         typed.Candidate,
			RetiredCandidates: typed.RetiredCandidates,
			FailureAudit:      typed.FailureAudit,
		}
		if err := u.cas(handle, typed, starting); err != nil {
			return nil, err
		}
		return u.rollbackStarting(ctx, handle, starting, cause)
	default:
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Unexpected state for start convergence", nil)
	}
}

// startFailedError 构造“clean rollback 后的启动失败”。
//
// resultingLifecycle/recoveryRequired 是 Agent 判断下一步的唯一稳定事实：stopped 表示可以再次
// start，needs-recovery 表示必须先收敛（由 publishStartRecovery 返回另一个 code）。
func startFailedError(cause error) error {
	pe := protocol.FromError(cause)
	if pe == nil {
		pe = protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
	}
	return operational(CodeStartFailed,
		"Session restart failed and was rolled back to stopped; Whistle storage was preserved",
		protocol.Object{
			"resultingLifecycle": string(session.StatusStopped),
			"recoveryRequired":   false,
			"priorError":         protocol.Object{"code": pe.Code, "message": pe.Message},
		})
}

// withLifecycle 在保留原始错误码的前提下补上结果的 lifecycle 事实。
func withLifecycle(err error, lifecycle session.Status, recoveryRequired bool) error {
	pe := protocol.FromError(err)
	if pe == nil {
		return err
	}
	pe.Details["resultingLifecycle"] = string(lifecycle)
	pe.Details["recoveryRequired"] = recoveryRequired
	return pe
}
