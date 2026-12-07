package attach

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// AttachInput 是 `session attach` 在锁外解析出的目标。
//
// Target 是 resolver 的快照；事务会在锁内重新读取并以 durable state 为准。
type AttachInput struct {
	// Target 是已通过 selector/name 索引交叉校验的目标 state。
	Target session.State
	// OperationID 是本次 attach 的 operation。
	OperationID string
	// BindingID 是新绑定的不可变 UUID。
	BindingID string
}

// AttachResult 是一次 attach 的事实。
type AttachResult struct {
	// Changed 为 false 表示幂等 fast path（最近绑定已指向同一目标且反向索引一致）。
	Changed bool
	// State 是事务后的目标 state。
	State session.State
	// Cwd 是发起命令的 canonical 工作目录。
	Cwd workspace.Canonical
	// BindingRoot 是实际写入绑定的 ancestors 层级。
	BindingRoot workspace.Canonical
	// PreviousState 是 rebind 前的旧目标（没有旧绑定时为 nil）。
	PreviousState session.State
	// AttachedAt 是（既有或新的）绑定时间。
	AttachedAt string
	// RemovedOrphans 是容量回收时删除的 orphan 数量。
	RemovedOrphans int
	// RecoveredPrevious 表示本次调用先收敛了上一条 pending journal。
	RecoveredPrevious bool
	// RecoveredCurrent 表示本次事务在写入失败后于同一次调用内收敛。
	RecoveredCurrent bool
}

// DetachResult 是一次 detach 的事实。
type DetachResult struct {
	// Changed 为 false 表示当前目录没有任何绑定。
	Changed bool
	// Cwd 是发起命令的 canonical 工作目录。
	Cwd workspace.Canonical
	// BindingRoot 是被删除的绑定层级；没有绑定时为 nil。
	BindingRoot *workspace.Canonical
	// DetachedState 是被移除绑定的 Session。
	DetachedState session.State
	// EffectiveStateAfter 是 detach 后当前目录继承到的祖先绑定目标。
	EffectiveStateAfter session.State
	// RecoveredPrevious 表示本次调用先收敛了上一条 pending journal。
	RecoveredPrevious bool
	// RecoveredCurrent 表示本次事务在写入失败后于同一次调用内收敛。
	RecoveredCurrent bool
}

// Attach 把当前 workspace 绑定到目标 Session。
//
// 顺序固定：coordinator 在 attachments 临界区内先 reconcile 既有 journal，再调用 planner 重新
// 发现 nearest binding、重读目标 state、校验 lifecycle/容量并发布事务。幂等 fast path 不写
// journal、不增加 revision。
func (s *Service) Attach(input AttachInput) (AttachResult, error) {
	cwd, err := s.deps.Identity.Current()
	if err != nil {
		return AttachResult{}, err
	}
	result := AttachResult{Cwd: cwd}
	targetID := input.Target.Identity().ID
	var finalState session.State
	var previousState session.State
	var limited int
	var reclaimable int
	planned, err := s.coordinator.ExecutePlanned(input.OperationID, lock.OperationSessionAttach,
		func() (*workspace.Journal, error) {
			located, err := s.discovery.FindNearest(cwd)
			if err != nil {
				return nil, err
			}
			bindingRoot := cwd
			var current *workspace.Binding
			if located != nil {
				bindingRoot = located.Workspace
				binding := located.Binding
				current = &binding
			}
			target, err := s.readRequired(targetID)
			if err != nil {
				return nil, err
			}
			if current != nil && current.SessionID == targetID {
				// 幂等 fast path：不写 journal、不增加 revision，但必须证明双向索引完全一致。
				if err := assertExactReverse(target, current); err != nil {
					return nil, err
				}
				result.BindingRoot = bindingRoot
				result.State = target
				result.AttachedAt = current.AttachedAt
				return nil, nil
			}
			if err := assertAttachLifecycle(target); err != nil {
				return nil, err
			}
			if err := assertCreationCommitClear(target); err != nil {
				return nil, err
			}
			if err := withinRecoveryCap(target); err != nil {
				return nil, err
			}
			orphans, err := s.capacityOrphans(target)
			if err != nil {
				return nil, err
			}
			if len(orphans) > 0 && reclaimable < len(orphans) {
				reclaimable = len(orphans)
			}
			if len(target.Identity().Attachments) > session.MaxAttachments {
				if len(orphans) == 0 {
					return nil, attachmentLimitError(0)
				}
				// 只做单调减少的容量回收，然后如实返回“上限仍然已满”。
				gc, err := s.buildMutation(mutationInput{
					target:         target,
					bindingRoot:    bindingRoot,
					currentBinding: nil,
					bindingID:      input.BindingID,
					operationID:    input.OperationID,
					kind:           workspace.KindCapacityGC,
					orphans:        orphans,
					removeOnly:     true,
				})
				if err != nil {
					return nil, err
				}
				finalState = gc.finalState
				previousState = gc.previousState
				limited = len(orphans)
				journal := gc.journal
				return &journal, nil
			}
			kind := workspace.KindAttach
			if current != nil {
				kind = workspace.KindRebind
			}
			if len(orphans) > 0 {
				kind = workspace.KindCapacityGC
			}
			mutation, err := s.buildMutation(mutationInput{
				target:         target,
				bindingRoot:    bindingRoot,
				currentBinding: current,
				bindingID:      input.BindingID,
				operationID:    input.OperationID,
				kind:           kind,
				orphans:        orphans,
			})
			if err != nil {
				return nil, err
			}
			finalState = mutation.finalState
			previousState = mutation.previousState
			result.BindingRoot = bindingRoot
			result.AttachedAt = mutation.attachedAt
			journal := mutation.journal
			return &journal, nil
		},
		func(journal *workspace.Journal) error { return s.admitMutation(journal, targetID) })
	if err != nil {
		return result, err
	}
	result.RecoveredPrevious = planned.RecoveredPrevious
	result.RecoveredCurrent = planned.RecoveredCurrent
	if limited > 0 {
		result.RemovedOrphans = limited
		return result, attachmentLimitError(limited)
	}
	if !planned.Executed {
		if result.State == nil {
			return result, workspace.RecoveryFailedError("attach-fast-path-state")
		}
		return result, nil
	}
	durable, err := s.readRequired(targetID)
	if err != nil {
		return result, err
	}
	if err := assertDigestMatches(durable, finalState); err != nil {
		return result, err
	}
	result.Changed = true
	result.State = durable
	result.PreviousState = previousState
	result.RemovedOrphans = reclaimable
	return result, nil
}

// Detach 删除当前目录最近的 binding。
//
// nearest discovery 在 reconcile 之后、同一个 attachments 临界区内重新执行：并发 attach 不能让
// 本命令删除错误的祖先层级。一次调用只删除一层，不级联删除 ancestors。
func (s *Service) Detach(operationID string) (DetachResult, error) {
	cwd, err := s.deps.Identity.Current()
	if err != nil {
		return DetachResult{}, err
	}
	result := DetachResult{Cwd: cwd}
	var finalState session.State
	planned, err := s.coordinator.ExecutePlanned(operationID, lock.OperationSessionDetach,
		func() (*workspace.Journal, error) {
			located, err := s.discovery.FindNearest(cwd)
			if err != nil {
				return nil, err
			}
			if located == nil {
				return nil, nil
			}
			target, err := s.readRequired(located.Binding.SessionID)
			if err != nil {
				return nil, err
			}
			if err := assertCreationCommitClear(target); err != nil {
				return nil, err
			}
			if err := withinRecoveryCap(target); err != nil {
				return nil, err
			}
			binding := located.Binding
			if err := assertExactReverse(target, &binding); err != nil {
				return nil, err
			}
			mutation, err := s.buildMutation(mutationInput{
				target:         target,
				bindingRoot:    located.Workspace,
				currentBinding: &binding,
				bindingID:      binding.BindingID,
				operationID:    operationID,
				kind:           workspace.KindDetach,
				removeOnly:     true,
			})
			if err != nil {
				return nil, err
			}
			root := located.Workspace
			result.BindingRoot = &root
			result.DetachedState = target
			finalState = mutation.finalState
			journal := mutation.journal
			return &journal, nil
		},
		func(journal *workspace.Journal) error { return s.admitMutation(journal, "") })
	if err != nil {
		return result, err
	}
	result.RecoveredPrevious = planned.RecoveredPrevious
	result.RecoveredCurrent = planned.RecoveredCurrent
	if !planned.Executed {
		return result, nil
	}
	if result.BindingRoot == nil || result.DetachedState == nil {
		return result, workspace.RecoveryFailedError("detach-plan-state")
	}
	durable, err := s.readRequired(result.DetachedState.Identity().ID)
	if err != nil {
		return result, err
	}
	if err := assertDigestMatches(durable, finalState); err != nil {
		return result, err
	}
	result.Changed = true
	effective, err := s.discovery.FindNearest(cwd)
	if err != nil {
		return result, err
	}
	if effective == nil {
		return result, nil
	}
	state, err := s.readRequired(effective.Binding.SessionID)
	if err != nil {
		return result, err
	}
	binding := effective.Binding
	if err := assertExactReverse(state, &binding); err != nil {
		return result, err
	}
	result.EffectiveStateAfter = state
	return result, nil
}

// CommitNew 完成 `session new` 的初始 attachment 事务。
//
// 它只接受 running + `auto-attach-pending`（发布 new-commit journal 并把 marker 推进为
// `attachment-verified-name-pending`）或 running + `attachment-verified-name-pending`（幂等
// no-op，由调用方继续 name/marker 收尾）。
func (s *Service) CommitNew(state *session.RunningState) (*session.RunningState, PlannedResult, error) {
	if state == nil || state.CreationCommit == nil {
		return nil, PlannedResult{}, creationCommitPendingError(state)
	}
	commit := state.CreationCommit
	if commit.OperationID != commit.AutoAttachPlan.OperationID {
		return nil, PlannedResult{}, bindingCorrupt("creation-plan-operation")
	}
	recoveredPrevious, err := s.coordinator.Reconcile(commit.OperationID)
	if err != nil {
		return nil, PlannedResult{}, err
	}
	current, err := s.readRequired(state.ID)
	if err != nil {
		return nil, PlannedResult{}, err
	}
	running, ok := current.(*session.RunningState)
	if !ok || running.CreationCommit == nil {
		return nil, PlannedResult{}, creationCommitPendingError(current)
	}
	liveCommit := running.CreationCommit
	plan := liveCommit.AutoAttachPlan
	bindingRoot := workspace.Canonical{Path: plan.BindingRoot, Hash: plan.WorkspaceHash}
	if err := bindingRoot.Validate(); err != nil {
		return nil, PlannedResult{}, err
	}
	currentBinding, err := s.deps.Bindings.Read(bindingRoot)
	if err != nil {
		return nil, PlannedResult{}, err
	}
	if liveCommit.Phase == "attachment-verified-name-pending" {
		// 幂等重放：binding 与反向索引必须仍然 exact，缺一不可。
		if currentBinding == nil || currentBinding.SessionID != running.ID {
			return nil, PlannedResult{}, bindingCorrupt("pending-binding-absent")
		}
		if err := assertExactReverse(running, currentBinding); err != nil {
			return nil, PlannedResult{}, err
		}
		return running, PlannedResult{RecoveredPrevious: recoveredPrevious}, nil
	}
	if liveCommit.Phase != "auto-attach-pending" {
		return nil, PlannedResult{}, bindingCorrupt("creation-commit-phase")
	}
	expectedDigest, err := workspace.BindingDigest(currentBinding)
	if err != nil {
		return nil, PlannedResult{}, err
	}
	if !digestEqual(expectedDigest, plan.ExpectedBindingDigest) {
		return nil, PlannedResult{}, bindingCorrupt("creation-expected-binding")
	}
	if currentBinding != nil && currentBinding.SessionID == running.ID {
		// Forward/reverse 已改变但 marker 未随 exact-final state 推进：不可能是合法 stable state。
		return nil, PlannedResult{}, bindingCorrupt("creation-binding-marker-drift")
	}
	mutation, err := s.buildMutation(mutationInput{
		target:         running,
		bindingRoot:    bindingRoot,
		currentBinding: currentBinding,
		bindingID:      plan.BindingID,
		operationID:    liveCommit.OperationID,
		kind:           workspace.KindNewCommit,
		advanceMarker:  liveCommit,
	})
	if err != nil {
		return nil, PlannedResult{}, err
	}
	journal := mutation.journal
	planned, err := s.coordinator.ExecutePlanned(liveCommit.OperationID, lock.OperationSessionNew,
		func() (*workspace.Journal, error) { return &journal, nil },
		func(planned *workspace.Journal) error { return s.admitMutation(planned, running.ID) })
	if err != nil {
		return nil, PlannedResult{}, err
	}
	durable, err := s.readRequired(running.ID)
	if err != nil {
		return nil, PlannedResult{}, err
	}
	if err := assertDigestMatches(durable, mutation.finalState); err != nil {
		return nil, PlannedResult{}, err
	}
	verified, ok := durable.(*session.RunningState)
	if !ok || verified.CreationCommit == nil ||
		verified.CreationCommit.Phase != "attachment-verified-name-pending" {
		return nil, PlannedResult{}, bindingCorrupt("new-commit-marker")
	}
	planned.RecoveredPrevious = planned.RecoveredPrevious || recoveredPrevious
	return verified, planned, nil
}

// FinalizePendingCreation 完成 initial `session new` 的 attachment/name/marker 三阶段收尾。
//
// 它是 marker clear 的唯一实现：显式 attach 只有在当前 workspace 与持久化 plan 完全相同时才允许
// 调用（见 `AttachFromCreationPlan`）。成功返回 marker 已清除的 running state；失败保留已证明健康
// 的 running 实例与 pending marker，由同名 `new` 继续收敛。
func (s *Service) FinalizePendingCreation(sessionID string) (*session.RunningState, []protocol.Warning, error) {
	current, err := s.readRequired(sessionID)
	if err != nil {
		return nil, nil, err
	}
	running, ok := current.(*session.RunningState)
	if !ok {
		return nil, nil, creationCommitPendingError(current)
	}
	if running.CreationCommit == nil {
		return running, nil, nil
	}
	warnings := []protocol.Warning{}
	verified, planned, err := s.CommitNew(running)
	if err != nil {
		return nil, warnings, err
	}
	if planned.RecoveredPrevious {
		warnings = append(warnings, warning(WarningAttachmentRecovered,
			"Recovered a previous workspace attachment transaction before finalizing creation.", nil))
	}
	if planned.RecoveredCurrent {
		warnings = append(warnings, warning(WarningTransactionRecovered,
			"Recovered the initial workspace attachment after an interrupted write.", nil))
	}
	if verified.CreationCommit == nil {
		return nil, warnings, bindingCorrupt("creation-marker-missing")
	}
	operationID := verified.CreationCommit.OperationID
	nameRelease, err := s.activateName(verified.ID, operationID)
	if err != nil {
		return nil, warnings, err
	}
	if nameRelease != nil {
		// name 已经激活成功，只有 name 锁没确认释放：Session 仍按计划继续 clear marker，锁残留降级为
		// warning，而不是把已可用的创建伪装成失败。契约把 running 之后的锁释放失败固定为 warning。
		//
		// 这里不重新获取 name 锁、也不再等待它：残留的 canonical name 锁由 stale-lock 契约处理。marker
		// clear 只取 session 锁且从不等待 name 锁，因此不会形成 name↔session 的等待环；details 里保留
		// resource=name 让调用方把残留归到正确的锁上。
		warnings = append(warnings, warning(WarningLockReleaseFailed,
			"Session creation is finalizing, but its name lock could not be released safely.",
			protocol.Object{"resource": "name", "reasonCode": string(nameRelease.Reason)}))
	}
	finalized, cleared, err := s.clearCreationMarker(verified, operationID)
	if err != nil {
		return nil, warnings, err
	}
	if cleared != nil {
		warnings = append(warnings, warning(WarningLockReleaseFailed,
			"Session creation is finalizing, but its mutation lock could not be released safely.",
			protocol.Object{"reasonCode": string(cleared.Reason)}))
	}
	return finalized, warnings, nil
}

// AttachFromCreationPlan 判断目标是否仍处于“原 workspace 的 initial creation”状态。
//
// 只有 cwd 与持久化 plan 的 cwd 完全相同时才允许走 finalizer；其它 workspace 必须返回
// SESSION_CREATION_COMMIT_PENDING，否则初次 `new` 将永远无法收敛。
func (s *Service) AttachFromCreationPlan(state *session.RunningState, cwd workspace.Canonical) (bool, error) {
	if state.CreationCommit == nil {
		return false, nil
	}
	plan := state.CreationCommit.AutoAttachPlan
	if cwd.Path != plan.Cwd {
		return false, protocol.NewError(protocol.CategoryOperational, CodeCreationCommitPending,
			"Session creation must be finalized from its original workspace",
			protocol.Object{"sessionId": state.ID, "lifecycle": string(state.Lifecycle())}).
			WithHints(newSessionHint(state.Name))
	}
	switch state.CreationCommit.Phase {
	case "auto-attach-pending", "attachment-verified-name-pending":
		return true, nil
	default:
		return false, bindingCorrupt("creation-commit-phase")
	}
}

// CurrentWorkspace 返回当前进程工作目录的 canonical workspace。
//
// `session new` 的 retry 用它确认仍从原 canonical workspace 发起；它不做 discovery，也不写任何
// 文件。
func (s *Service) CurrentWorkspace() (workspace.Canonical, error) {
	return s.deps.Identity.Current()
}

// activateName 在 name 锁下把 reserved 记录推进到 active。
//
// name 激活失败返回 error；只有当激活已经成功、仅锁释放失败时返回非 nil 的 ReleaseResult，让调用方
// 把它降级为 warning——此时 Session 状态已经推进，把它报成创建失败会让 Agent 重试一次已完成的激活。
func (s *Service) activateName(sessionID, operationID string) (*lock.ReleaseResult, error) {
	state, err := s.readRequired(sessionID)
	if err != nil {
		return nil, err
	}
	meta := state.Identity()
	handle, err := s.deps.Locks.Acquire(storage.SessionNameLockResource(meta.Name),
		lock.OperationSessionNameReconcile, operationID)
	if err != nil {
		return nil, protocol.FromError(err)
	}
	activateErr := func() error {
		record, err := s.deps.Repository.ReadNameRecord(meta.Name)
		if err != nil {
			return err
		}
		if record == nil || record.SessionID != meta.ID || record.CreationOperationID != meta.CreationOperationID {
			return protocol.NewError(protocol.CategoryOperational, session.CodeNameIndexCorrupt,
				"Session name reservation is inconsistent",
				protocol.Object{"name": meta.Name, "sessionId": meta.ID})
		}
		switch record.Phase {
		case session.NamePhaseActive:
			return nil
		case session.NamePhaseReserved:
			return s.deps.Repository.UpdateNameRecord(handle, record.Activated(s.deps.Clock))
		default:
			return protocol.NewError(protocol.CategoryOperational, session.CodeNameIndexCorrupt,
				"Session name reservation is inconsistent",
				protocol.Object{"name": meta.Name, "sessionId": meta.ID})
		}
	}()
	release := s.deps.Locks.Release(handle)
	if activateErr != nil {
		return nil, activateErr
	}
	if !release.Released {
		// 激活已成功，释放失败是次生诊断：返回结果而不是 error，由调用方决定 warning/residual。
		return &release, nil
	}
	return nil, nil
}

// clearCreationMarker 在 session 锁下验证冻结绑定并清除 creationCommit。
//
// 这个 CAS 是 `session new` 的 durable success linearization point：它与 marker 清除是同一次
// revision 推进，因此不会出现“running 已返回但 plan 指向的绑定已被改掉”的窗口。第二个返回值
// 只在“marker 已清除但锁未释放”时非 nil，由调用方降级为 warning。
func (s *Service) clearCreationMarker(
	state *session.RunningState,
	operationID string,
) (*session.RunningState, *lock.ReleaseResult, error) {
	commit := state.CreationCommit
	if commit == nil {
		return state, nil, nil
	}
	handle, err := s.deps.Locks.Acquire(storage.SessionLockResource(state.ID),
		lock.OperationSessionNew, operationID)
	if err != nil {
		return nil, nil, protocol.FromError(err)
	}
	var finalized *session.RunningState
	clearErr := func() error {
		current, err := s.readRequired(state.ID)
		if err != nil {
			return err
		}
		fresh, ok := current.(*session.RunningState)
		if !ok || fresh.CreationCommit == nil {
			return protocol.NewError(protocol.CategoryOperational, CodeCreationCommitConflict,
				"Initial session creation marker changed concurrently",
				protocol.Object{"sessionId": state.ID})
		}
		if fresh.CreationCommit.OperationID != operationID ||
			fresh.CreationCommit.Phase != "attachment-verified-name-pending" {
			return protocol.NewError(protocol.CategoryOperational, CodeCreationCommitConflict,
				"Initial session creation marker changed concurrently",
				protocol.Object{"sessionId": state.ID})
		}
		plan := fresh.CreationCommit.AutoAttachPlan
		bindingRoot := workspace.Canonical{Path: plan.BindingRoot, Hash: plan.WorkspaceHash}
		binding, err := s.deps.Bindings.Read(bindingRoot)
		if err != nil {
			return err
		}
		if binding == nil || binding.SessionID != fresh.ID || binding.BindingID != plan.BindingID {
			return bindingCorrupt("finalize-binding")
		}
		if err := assertExactReverse(fresh, binding); err != nil {
			return err
		}
		meta := fresh.Meta
		meta.Revision = fresh.Revision + 1
		meta.UpdatedAt = s.now()
		if meta.UpdatedAt < fresh.UpdatedAt {
			meta.UpdatedAt = fresh.UpdatedAt
		}
		next := &session.RunningState{
			Meta:           meta,
			Status:         session.StatusRunning,
			Storage:        fresh.Storage,
			CurrentRun:     fresh.CurrentRun,
			CreationCommit: nil,
			ActiveRound:    fresh.ActiveRound,
			FailureAudit:   fresh.FailureAudit,
		}
		if err := s.deps.Repository.CompareAndSwapState(handle, fresh.Revision, next); err != nil {
			return err
		}
		finalized = next
		return nil
	}()
	release := s.deps.Locks.Release(handle)
	if clearErr != nil {
		return nil, nil, clearErr
	}
	if !release.Released {
		return finalized, &release, nil
	}
	return finalized, nil, nil
}

// assertDigestMatches 要求 durable state 与事务 final state 完全一致。
func assertDigestMatches(durable, final session.State) error {
	if durable == nil || final == nil || durable.Identity().ID != final.Identity().ID {
		return workspace.RecoveryFailedError("final-state-identity")
	}
	left, err := workspace.DigestOfState(durable)
	if err != nil {
		return err
	}
	right, err := workspace.DigestOfState(final)
	if err != nil {
		return err
	}
	if left != right {
		return workspace.RecoveryFailedError("final-state-not-applied")
	}
	return nil
}

// attachmentLimitError 构造 16 条正常上限错误。
func attachmentLimitError(removed int) *protocol.Error {
	details := protocol.Object{"limit": session.MaxAttachments}
	if removed > 0 {
		details["removedOrphans"] = removed
	}
	return protocol.NewError(protocol.CategoryOperational, CodeAttachmentLimitReached,
		"Session attachment limit was reached", details)
}
