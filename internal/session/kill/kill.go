// Package kill 实现 `w2x session kill` 用例：永久删除一个 managed Session 及其全部 w2x owned
// 资源，只留下一条不含敏感信息的 kill receipt。
//
// 职责边界：
//   - 显式目标解析（UUID 或 current name，绝不回退到 W2X_SESSION/workspace attachment）；
//   - destructive 之前的准入证明（running 复用 stop 的组合证明；stopped 证明 storage/path 归属；
//     candidate/needs-recovery 按 checkpoint 识别 owned 进程），失败时保持原 state 且零副作用；
//   - `prepared-capacity` 回执预留 → killing commit → 分批删除（每批 checkpoint）→ completed 与
//     name mapping 收尾；
//   - 公开 DTO（receipt 形状，不含 nonce、PID、内部路径）。
//
// 不负责：命令解析与输出渲染（internal/commands/session）、回执账本自身的有界持久化
// （internal/session/killstore）、attachment 事务与 workspace 绑定校验（后续 ATTACH 包）、
// Rules/Values/Record/Round（检查点 2）。w2x 没有 Collector、Live Store 与第二份流量缓存。
package kill

import (
	"context"
	"errors"
	"time"

	configstore "w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/killstore"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// Locks 是 name/session mutation 锁的窄端口（与 `session new/start/stop` 共用同一实现）。
type Locks = provision.Locks

// WhistleProcess 是 kill 需要的 Whistle 进程与控制端口。
//
// 它比 candidate 装配多一个只读的 ProveOwnership：killing commit 之前必须先证明端口上的实例与
// 计划的 incarnation 一致；证明失败时保持原 state 且不发送任何 signal。
type WhistleProcess interface {
	provision.WhistleProcess
	// ProveOwnership 证明端口上的实例与计划属于同一 incarnation（只读）。
	ProveOwnership(ctx context.Context, p plan.Plan, client *control.Client) (proc.Ownership, *proc.ProofFailure)
}

// Limits 是 kill 的分段准入预算。
//
// 契约固定：进程阶段 15 秒（`w2 stop -S` invocation 最多 5 秒），storage/artifact 删除 30 秒。
// 这些数字是每个阶段的上限，不是整个命令的强制 wall-clock 上界：一个已开始的批次必须等到可记录结果。
type Limits struct {
	// ProcessDeadline 是停止 owned Whistle/进程树的预算。
	ProcessDeadline time.Duration
	// DeleteDeadline 是 storage/runtime/state 删除的预算。
	DeleteDeadline time.Duration
	// ProbeTimeout 是单次只读 control 探测的硬上限。
	ProbeTimeout time.Duration
	// ProofDeadline 是一次复合只读证明的总预算。
	ProofDeadline time.Duration
}

// DefaultLimits 返回生产预算。
func DefaultLimits() Limits {
	return Limits{
		ProcessDeadline: 15 * time.Second,
		DeleteDeadline:  30 * time.Second,
		ProbeTimeout:    2 * time.Second,
		ProofDeadline:   5 * time.Second,
	}
}

// withDefaults 补齐零值。
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.ProcessDeadline <= 0 {
		l.ProcessDeadline = defaults.ProcessDeadline
	}
	if l.DeleteDeadline <= 0 {
		l.DeleteDeadline = defaults.DeleteDeadline
	}
	if l.ProbeTimeout <= 0 {
		l.ProbeTimeout = defaults.ProbeTimeout
	}
	if l.ProofDeadline <= 0 {
		l.ProofDeadline = defaults.ProofDeadline
	}
	return l
}

// Deps 是 kill 的全部外部依赖。
//
// 必填：Paths、Repository、Locks、Store、Process、Identity。其余字段为零值时由 New 补默认实现。
type Deps struct {
	// IdentityWait 注入身份重读退避；nil 使用可取消 timer。
	IdentityWait func(context.Context, time.Duration) bool
	// Paths 是 <HOME>/.w2x/go-v1 布局。
	Paths storage.Paths
	// Repository 是 session state 与 name 索引的持久化入口。
	Repository *session.Repository
	// Locks 是 session/name mutation 锁端口。
	Locks Locks
	// Store 是 kill 回执账本（自带 kill-audit 锁）。
	Store *killstore.Store
	// Process 是 Whistle 进程与控制端口。
	Process WhistleProcess
	// Identity 观察 PID 的 birth token。
	Identity process.Identity
	// Clock 提供状态时间戳；默认系统时钟。
	Clock session.Clock
	// ControlClient 构造本地 control 客户端；默认 control.New。
	ControlClient func(port int) (*control.Client, error)
	// NewUUID 生成 lowercase UUID v4；默认 session.NewUUIDv4。
	NewUUID func() (string, error)
	// Attachments 是 workspace 绑定证明与 detach-all 批次的服务（必填）。
	Attachments *attach.Service
	// Rounds 是 Round 终态账本的最小写入入口（必填）。
	//
	// kill 必须能在不可逆 commit 之后给被 fence 的 Round 留下终态证据；生产装配注入与
	// `session new/start` 同一个 config store 实例。
	Rounds *configstore.Store
	// Limits 是分段预算。
	Limits Limits
}

// UseCase 是 `session kill` 的唯一编排入口。
type UseCase struct {
	deps Deps
	prov provision.Deps
}

// New 校验必填依赖并补齐默认实现。
func New(deps Deps) (*UseCase, error) {
	if deps.Paths.Root() == "" {
		return nil, errors.New("session kill: storage paths are required")
	}
	if deps.Repository == nil {
		return nil, errors.New("session kill: state repository is required")
	}
	if deps.Locks == nil {
		return nil, errors.New("session kill: locks are required")
	}
	if deps.Store == nil {
		return nil, errors.New("session kill: kill receipt store is required")
	}
	if deps.Process == nil {
		return nil, errors.New("session kill: Whistle process port is required")
	}
	if deps.Identity == nil {
		return nil, errors.New("session kill: process identity is required")
	}
	if deps.Attachments == nil {
		return nil, errors.New("session kill: attachment service is required")
	}
	if deps.Rounds == nil {
		return nil, errors.New("session kill: round terminal writer is required")
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	if deps.NewUUID == nil {
		deps.NewUUID = session.NewUUIDv4
	}
	if deps.ControlClient == nil {
		// kill 自己也直接构造 control 客户端（证明与停止），不能只靠 provision 内部补默认值，
		// 否则生产装配漏注入时这里第一次探测就 panic。
		deps.ControlClient = control.New
	}
	deps.Limits = deps.Limits.withDefaults()
	prov, err := provision.New(provision.Deps{
		Paths:        deps.Paths,
		Process:      deps.Process,
		Identity:     deps.Identity,
		IdentityWait: deps.IdentityWait,
		Clock:        deps.Clock,
		// kill 只重建已持久化的计划（RebuildPlan/PlanFromRun），不会 spawn；环境快照不参与派生路径。
		Environment: func() []string { return nil },
	})
	if err != nil {
		return nil, err
	}
	return &UseCase{deps: deps, prov: prov}, nil
}

// Input 是 `session kill` 的输入。
type Input struct {
	// Session 是必填的显式 positional selector（UUID 或 current name）。
	Session string
	// Force 只绕过多 workspace 共享保护，不绕过 ownership/path 证明。
	Force bool
}

// Result 是一次 kill 的 durable 结论。
type Result struct {
	// Receipt 是本次（或既有）回执。
	Receipt killstore.Receipt
	// Changed 表示本次调用真的推进了永久删除；幂等 retry 为 false。
	Changed bool
	// Warnings 是成功但非致命的诊断。
	Warnings []protocol.Warning
	// Hints 是给 Agent 的下一步建议。
	Hints []protocol.Hint
}

// Kill 执行一次 `session kill`。
//
// 顺序固定：校验 selector → 解析（只查 current state/name）→ session 锁 → 重新读取 state →
// 准入证明 → 回执容量预留（含 claim）→ killing commit → 分批删除（每批 checkpoint）→
// completed 与 name mapping 收尾。
func (u *UseCase) Kill(ctx context.Context, input Input) (Result, error) {
	selector, err := session.ValidateSelector(input.Session)
	if err != nil {
		return Result{}, err
	}
	operationID, uuidErr := u.deps.NewUUID()
	if uuidErr != nil {
		return Result{}, protocol.Wrap(uuidErr, protocol.CategoryInternal, protocol.CodeInternal,
			"Kill operation ID could not be generated", nil)
	}
	switch selector.Kind {
	case session.SelectorUUID:
		return u.killByUUID(ctx, selector.Value, operationID, input.Force)
	case session.SelectorName:
		return u.killByName(ctx, selector.Value, operationID, input.Force)
	default:
		return Result{}, notFoundError(selector.Value)
	}
}

// killByUUID 按不可变 UUID 执行 kill。
//
// UUID selector 只匹配该 ID 的 current state 或回执：state 已消失且存在 completed 回执时返回
// exit 0 / changed:false / SESSION_ALREADY_KILLED，绝不重建 state。
func (u *UseCase) killByUUID(ctx context.Context, sessionID, operationID string, force bool) (Result, error) {
	state, err := u.deps.Repository.ReadState(sessionID)
	if err != nil {
		return Result{}, err
	}
	if state == nil {
		return u.killWithoutState(ctx, sessionID, operationID, force)
	}
	if err := u.assertNameIndex(state.Identity()); err != nil {
		return Result{}, err
	}
	return u.killState(ctx, state, operationID, force)
}

// killByName 按 current name 执行 kill。
//
// name selector 只解析 current mapping，绝不按历史回执回退；reserved 记录 + 缺失 state 是
// `session new` 的崩溃窗口，kill 可以把这次 reservation 当作“全部资源都不存在”的目标终止。
func (u *UseCase) killByName(ctx context.Context, name, operationID string, force bool) (Result, error) {
	record, err := u.deps.Repository.ReadNameRecord(name)
	if err != nil {
		return Result{}, err
	}
	if record == nil {
		return Result{}, notFoundError(name)
	}
	state, err := u.deps.Repository.ReadState(record.SessionID)
	if err != nil {
		return Result{}, err
	}
	if state == nil {
		if record.Phase == session.NamePhaseActive {
			// active 记录指向缺失 state 只允许由回执解释；name selector 不查历史回执。
			return Result{}, operational(CodeNameIndexCorrupt,
				"Session name index is inconsistent with the durable state",
				protocol.Object{"name": name, "reason": "active-record-without-state"})
		}
		return u.killReservation(ctx, name, record.SessionID, operationID, force)
	}
	meta := state.Identity()
	if meta.Name != record.Name || meta.CreationOperationID != record.CreationOperationID {
		return Result{}, operational(CodeNameIndexCorrupt,
			"Session name index is inconsistent with the durable state",
			protocol.Object{"name": name, "reason": "state-name-mismatch"})
	}
	return u.killState(ctx, state, operationID, force)
}

// killState 对存在的 durable state 执行 kill。
//
// 先按普通 attachment 事务协议 reconcile 既有 journal（不持 session 锁），再获取 session 锁；
// 若锁内发现新的 pending journal 涉及本 UUID，释放锁、reconcile 后重试（有界），绝不在持
// session 锁时反向获取 attachments 锁。
func (u *UseCase) killState(ctx context.Context, state session.State, operationID string, force bool) (Result, error) {
	sessionID := state.Identity().ID
	if _, err := u.deps.Attachments.Reconcile(operationID); err != nil {
		return Result{}, err
	}
	warnings := []protocol.Warning{}
	for attempt := 0; attempt < 3; attempt++ {
		handle, err := u.deps.Locks.Acquire(storage.SessionLockResource(sessionID),
			lock.OperationSessionKill, operationID)
		if err != nil {
			return Result{}, protocol.FromError(err)
		}
		// 重新读取：解析与取锁之间可能已有另一个 mutation（例如 stop 刚好完成）。
		current, err := u.deps.Repository.ReadState(sessionID)
		if err != nil {
			return Result{}, u.releaseAfterFailure(handle, err)
		}
		if current == nil {
			warnings = append(warnings, u.release(handle)...)
			result, receiptErr := u.killWithoutState(ctx, sessionID, operationID, force)
			if receiptErr != nil {
				return Result{}, receiptErr
			}
			result.Warnings = append(warnings, result.Warnings...)
			return result, nil
		}
		involved, pendingErr := u.deps.Attachments.PendingInvolves(sessionID)
		if pendingErr != nil {
			return Result{}, u.releaseAfterFailure(handle, pendingErr)
		}
		if involved {
			warnings = append(warnings, u.release(handle)...)
			if _, reconcileErr := u.deps.Attachments.Reconcile(operationID); reconcileErr != nil {
				return Result{}, reconcileErr
			}
			continue
		}
		var result Result
		var killErr error
		if killing, ok := current.(*session.KillingState); ok {
			result, killErr = u.resumeKilling(ctx, killing, handle, force)
		} else {
			// durable `completing` 已取得 normal terminal fence：先按该 fence 完成终态并清指针，
			// 再继续准入证明。它不属于「被 kill abort」的 Round，因此不产生 abortedRounds。
			settled, settleErr := u.settleCompletingRound(current, handle)
			if settleErr != nil {
				return Result{}, u.releaseAfterFailure(handle, settleErr)
			}
			result, killErr = u.startKill(ctx, settled, operationID, handle, force)
		}
		if killErr != nil {
			return Result{}, u.releaseAfterFailure(handle, killErr)
		}
		result.Warnings = append(warnings, result.Warnings...)
		return result, nil
	}
	return Result{}, operational(CodeKillInProgress,
		"A workspace attachment transaction kept involving this session; retry the kill",
		protocol.Object{"sessionId": sessionID}).
		WithHints(killInProgressHint(sessionID))
}

// startKill 是“尚未提交”的目标：证明 → 预留回执 → killing commit → 清理。
func (u *UseCase) startKill(
	ctx context.Context,
	state session.State,
	operationID string,
	handle *lock.Handle,
	force bool,
) (Result, error) {
	tgt, buildErr := u.buildTarget(state)
	if buildErr != nil {
		return Result{}, buildErr
	}
	// workspace 绑定证明：正常路径只按 reverse index 直读，索引不一致才做 bounded flat scan。
	// uncertain binding 在这里就 fail closed，--force 也不能绕过。
	workspaceProof, proofProofErr := u.deps.Attachments.InspectForKillStable(state)
	if proofProofErr != nil {
		return Result{}, proofProofErr
	}
	if err := u.guardWorkspaces(tgt, workspaceProof, force); err != nil {
		return Result{}, err
	}
	if err := u.validateTargetPaths(tgt); err != nil {
		return Result{}, err
	}
	// 准入证明必须在任何写操作之前完成：证明失败时保持原 state，且没有回执、没有 signal。
	owned, missing, proofErr := u.proveAdmission(ctx, state, tgt)
	if err := isCancelled(ctx); err != nil {
		return Result{}, err
	}
	if proofErr != nil {
		return Result{}, proofErr
	}
	digest, digestErr := stateDigest(state)
	if digestErr != nil {
		return Result{}, digestErr
	}
	claimToken, tokenErr := u.deps.NewUUID()
	if tokenErr != nil {
		return Result{}, internalError("Kill claim token could not be generated")
	}
	receiptID, receiptErr := u.deps.NewUUID()
	if receiptErr != nil {
		return Result{}, internalError("Kill receipt ID could not be generated")
	}
	lifecycle := string(tgt.previousLifecycle)
	// 本次 commit 会 fence 哪些 Round 必须在 reserve 之前定下来：回执是 crash 之后唯一的证据。
	abortedRounds := abortedRoundIDs(state)
	reservation, reserveErr := u.deps.Store.Reserve(ctx, killstore.ReserveInput{
		OperationID:       operationID,
		ReceiptID:         receiptID,
		SessionID:         tgt.sessionID,
		SessionName:       tgt.name,
		Target:            killstore.Target{Kind: tgt.kind},
		PreviousLifecycle: &lifecycle,
		StateDigest:       &digest,
		ClaimToken:        claimToken,
		AbortedRounds:     abortedRounds,
	})
	if reserveErr != nil {
		return Result{}, reserveErr
	}
	if reservation.Kind == killstore.ReserveKindCompleted {
		// state 仍然存在却已有 completed 回执：回执与 durable state 互相矛盾，不能把一次真实
		// Session 当作“已删除”而跳过，也不能猜哪一侧可信。
		return Result{}, operational(killstore.CodeCorrupt,
			"A completed kill receipt exists for a session that still has durable state",
			protocol.Object{"sessionId": tgt.sessionID})
	}
	if reservation.Receipt.OperationID != operationID {
		// 接管了别人的 operation：后续 Mutate 都必须用回执里的 operation ID。
		operationID = reservation.Receipt.OperationID
		receiptID = reservation.Receipt.ReceiptID
	}
	// Short commit：只有本地 CAS。killing state 是本次删除的不可逆 commit 点；从这里开始不再重做
	// admission（也就不会因为 nonce 再拒一次，避免 Session 永久停在 killing）。
	killing := u.killingState(state, operationID, receiptID, tgt, pendingKillResources())
	if err := u.deps.Repository.CompareAndSwapState(handle, state.Identity().Revision, killing); err != nil {
		// commit 失败：取消本次自己建立的 claim（仍持 session lock，且没有 killing state）。
		_ = u.deps.Store.Cancel(tgt.sessionID, operationID, claimToken)
		return Result{}, err
	}
	// state 是删除期间的权威；receipt 保持 prepared，直到删除 state 前补齐。
	warnings := append([]protocol.Warning{}, abortedRoundWarning(abortedRounds)...)
	if missing {
		warnings = append(warnings, processAlreadyGoneWarning(state))
	}
	if workspaceProof.ScanRecovered {
		warnings = append(warnings, warning(WarningBindingsRecovered,
			"Recovered workspace bindings with a bounded scan because the reverse index was inconsistent.",
			protocol.Object{"workspaceCount": len(workspaceProof.Bindings)}))
	}
	if workspaceProof.Recovered {
		warnings = append(warnings, warning(WarningAttachmentsRecovered,
			"Recovered a previous workspace attachment transaction before committing the kill.", nil))
	}
	return u.cleanup(ctx, killing, tgt, owned, handle, force, warnings)
}

// resumeKilling 从 durable killing state 继续（commit 之后的恢复路径）。
//
// 这里不再做 admission 证明：kill 的授权在 commit 那一刻已经取得且不可逆。`resources.process`
// 仍为 pending 时重新观察记录的 run PID：same 才做完整 live 证明（nonce 守卫在里面），unknown
// 返回 SESSION_OWNERSHIP_UNPROVEN 等下次重试，missing/reused 直接当作“没有 owned root”继续清理，
// 不再查 nonce。
func (u *UseCase) resumeKilling(
	ctx context.Context,
	killing *session.KillingState,
	handle *lock.Handle,
	force bool,
) (Result, error) {
	receipt, lookupErr := u.deps.Store.Lookup(killing.ID)
	if lookupErr != nil {
		return Result{}, lookupErr
	}
	if receipt == nil || receipt.OperationID != killing.Operation.OperationID {
		return Result{}, operational(killstore.CodeCorrupt,
			"The killing session has no matching kill receipt",
			protocol.Object{"sessionId": killing.ID})
	}
	tgt, buildErr := u.resumeTarget(killing)
	if buildErr != nil {
		return Result{}, buildErr
	}
	owned, missing, proofErr := u.proveResume(ctx, killing, tgt)
	if proofErr != nil {
		return Result{}, proofErr
	}
	warnings := append(abortedRoundWarning(receipt.AbortedRounds),
		warning(WarningLifecycleRecovered,
			"The interrupted kill was resumed from its last verified batch.", nil))
	if missing {
		warnings = append(warnings, processAlreadyGoneWarning(killing))
	}
	return u.cleanup(ctx, killing, tgt, owned, handle, force, warnings)
}

// cleanup 执行分批删除。
//
// 每个批次成功后只写 authoritative killing state；receipt 可以落后。删除 state 之前必须
// 在 `session lock → kill-audit lock` 下发布 resources-deleted receipt，作为 state 消失后的恢复入口。
func (u *UseCase) cleanup(
	ctx context.Context,
	killing *session.KillingState,
	tgt target,
	owned processState,
	handle *lock.Handle,
	force bool,
	warnings []protocol.Warning,
) (Result, error) {
	resources := killing.Operation.Resources
	current := killing
	// Round 终态先于进程/资源批次：commit 之后的第一件事是把 aborting fence 收敛成 terminal 并清快照，
	// 这样后续批次失败重试时不会重复写终态，也不会在删除配置子树之后才发现账本还没写。
	if finalized, roundErr := u.finalizeAbortingRound(killing, handle); roundErr != nil {
		return Result{}, u.incomplete(tgt.sessionID, force, completedSteps(resources),
			stepPtr(killstore.StepProcess), "ROUND_TERMINAL_FAILED")
	} else {
		current = finalized
	}
	completed := completedSteps(resources)
	pending := killstore.NextStep(completed)

	deleteCtx, cancelDelete := context.WithTimeout(context.WithoutCancel(ctx), u.deps.Limits.DeleteDeadline)
	defer cancelDelete()
	processCtx, cancelProcess := context.WithTimeout(context.WithoutCancel(ctx), u.deps.Limits.ProcessDeadline)
	defer cancelProcess()

	for pending != nil {
		step := *pending
		// effect 边界复核：锁已不归本次调用时不允许继续删除。
		if err := u.deps.Locks.AssertOwned(handle); err != nil {
			return Result{}, u.incomplete(tgt.sessionID, force, completed, pending, "LOCK_LOST")
		}
		var next session.KillResources
		var stepErr string
		var residuals []session.Residual
		switch step {
		case killstore.StepProcess:
			if budgetExhausted(processCtx) {
				return Result{}, u.incomplete(tgt.sessionID, force, completed, pending, "PROCESS_BUDGET_EXHAUSTED")
			}
			next, stepErr, residuals = u.runProcessBatch(processCtx, tgt, resources, owned)
		case killstore.StepStorage:
			if budgetExhausted(deleteCtx) {
				return Result{}, u.incomplete(tgt.sessionID, force, completed, pending, "DELETE_BUDGET_EXHAUSTED")
			}
			next, stepErr = u.runStorageBatch(tgt, resources)
		case killstore.StepRuntime:
			if budgetExhausted(deleteCtx) {
				return Result{}, u.incomplete(tgt.sessionID, force, completed, pending, "DELETE_BUDGET_EXHAUSTED")
			}
			next, stepErr = u.runRuntimeBatch(tgt, resources)
		case killstore.StepOperations:
			if budgetExhausted(deleteCtx) {
				return Result{}, u.incomplete(tgt.sessionID, force, completed, pending, "DELETE_BUDGET_EXHAUSTED")
			}
			next, stepErr = u.runOperationsBatch(tgt, resources)
		case killstore.StepConfig:
			if budgetExhausted(deleteCtx) {
				return Result{}, u.incomplete(tgt.sessionID, force, completed, pending, "DELETE_BUDGET_EXHAUSTED")
			}
			next, stepErr = u.runConfigBatch(tgt, resources)
		case killstore.StepState:
			if budgetExhausted(deleteCtx) {
				return Result{}, u.incomplete(tgt.sessionID, force, completed, pending, "DELETE_BUDGET_EXHAUSTED")
			}
			return u.finishStateBatch(tgt, current, resources, completed, handle, force, warnings)
		default:
			return Result{}, internalError("Unknown kill step")
		}
		if stepErr != "" {
			failure := protocol.FromError(u.incomplete(tgt.sessionID, force, completed, pending, stepErr))
			if step == killstore.StepProcess {
				// 只附本次 stop 的安全摘要，不把先前 residual 冒充本轮事实，也不重新调用 Stop 取诊断。
				failure.Details["residuals"] = provision.ResidualDetails(residuals)
			}
			return Result{}, failure
		}
		resources = next
		completed = append(append([]killstore.Step{}, completed...), step)
		updated, advanceErr := u.advanceKilling(handle, current, resources, session.KillCleaning)
		if advanceErr != nil {
			return Result{}, advanceErr
		}
		current = updated
		pending = killstore.NextStep(completed)
	}
	return Result{}, internalError("Kill cleanup reached an inconsistent state")
}

// budgetExhausted 判断批次预算是否已经用尽。
//
// 只看 `ctx.Err()` 不够：`context.WithTimeout` 的错误由 timer goroutine 异步写入，deadline 刚过的那
// 一瞬间 `Err()` 仍可能是 nil，于是会在预算已耗尽时启动下一批破坏性操作，让“预算用尽”的结论取决于
// 调度时序。deadline 是权威事实，直接比较单调时钟；没有 deadline 表示无界（不会发生，调用方总是带
// 预算），按未耗尽处理。
func budgetExhausted(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return false
	}
	return !time.Now().Before(deadline)
}

// finishStateBatch 完成“detach-all + 删除 session state”批次。
//
// 契约顺序：先按同一个 attachment 事务协议删除全部 workspace 绑定（含 orphan 与 safe unindexed），
// 再让 receipt 进入 resources-deleted，随后删除 session state；detach 事务的 final state 仍是
// killing，所以 crash 后同一 UUID 的重试会幂等地继续。
//
// 事务锁序固定为 `attachments → sorted sessions`，因此这里必须先释放 kill 持有的 session lock，
// 事务完成后再重新取得它继续本批次；`session lock → attachments lock` 的嵌套是禁止的。
func (u *UseCase) finishStateBatch(
	tgt target,
	killing *session.KillingState,
	resources session.KillResources,
	completed []killstore.Step,
	handle *lock.Handle,
	force bool,
	warnings []protocol.Warning,
) (Result, error) {
	operationID := killing.Operation.OperationID
	warnings = append(warnings, u.release(handle)...)
	detach, detachErr := u.deps.Attachments.CommitKillDetachAll(killing)
	if detachErr != nil {
		return Result{}, u.incomplete(tgt.sessionID, force, completed, stepPtr(killstore.StepState),
			"WORKSPACE_DETACH_FAILED")
	}
	handle, err := u.deps.Locks.Acquire(storage.SessionLockResource(tgt.sessionID),
		lock.OperationSessionKill, operationID)
	if err != nil {
		return Result{}, u.incomplete(tgt.sessionID, force, completed, stepPtr(killstore.StepState),
			"SESSION_LOCK_UNAVAILABLE")
	}
	current, err := u.deps.Repository.ReadState(tgt.sessionID)
	if err != nil {
		return Result{}, u.releaseAfterFailure(handle, err)
	}
	fresh, ok := current.(*session.KillingState)
	if !ok || fresh.Operation.OperationID != operationID {
		return Result{}, u.releaseAfterFailure(handle, operational(CodeKillInProgress,
			"Session killing state changed during the attachment batch",
			protocol.Object{"sessionId": tgt.sessionID}))
	}
	if detach.AnyPresent {
		resources.WorkspaceBindings = session.KillResourceDeleted
	} else {
		resources.WorkspaceBindings = session.KillResourceVerifiedAbsent
	}
	if _, err := u.advanceKilling(handle, fresh, resources, session.KillResourcesDeleted); err != nil {
		return Result{}, u.releaseAfterFailure(handle, err)
	}
	receiptResources := killResources(resources)
	if _, err := u.deps.Store.Mutate(tgt.sessionID, operationID, func(receipt *killstore.Receipt) error {
		receipt.Resources = receiptResources
		receipt.Phase = killstore.PhaseResourcesDeleted
		receipt.CompletedSteps = completed
		receipt.PendingStep = stepPtr(killstore.StepState)
		receipt.DetachedWorkspaces = boundedWorkspaces(detach.Workspaces)
		return nil
	}); err != nil {
		return Result{}, u.incomplete(tgt.sessionID, force, completed, stepPtr(killstore.StepState),
			"RECEIPT_RESOURCES_DELETED_MIRROR_FAILED")
	}
	statePath, err := u.deps.Repository.StatePath(tgt.sessionID)
	if err != nil {
		return Result{}, u.releaseAfterFailure(handle, err)
	}
	removal := deleteStateDirectory(statePath)
	if removal.Kind != removalDeleted && removal.Kind != removalAbsent {
		reason := "STATE_DELETE_FAILED"
		if removal.Reason != "" {
			reason = "STATE_DELETE_" + removal.Reason
		}
		return Result{}, u.incomplete(tgt.sessionID, force, completed, stepPtr(killstore.StepState), reason)
	}
	// state 已经删除：session 锁必须在获取 name 锁之前释放（name lock 永不与 session lock 嵌套）。
	warnings = append(warnings, u.release(handle)...)
	completed = append(append([]killstore.Step{}, completed...), killstore.StepState)
	receiptResources.State = killstore.StatusDeleted
	return u.complete(tgt, operationID, receiptResources, completed, force, warnings)
}

// boundedWorkspaces 把 detachedWorkspaces 截断到回执上限。
func boundedWorkspaces(paths []string) []string {
	if len(paths) == 0 {
		return []string{}
	}
	if len(paths) > killstore.MaxDetachedWorkspaces {
		return paths[:killstore.MaxDetachedWorkspaces]
	}
	return paths
}

// complete 把回执标记 completed 并完成 name mapping 收尾。
//
// 它不重新获取 session lock：session state 已经删除，name lock 是这一步唯一的互斥边界。
func (u *UseCase) complete(
	tgt target,
	operationID string,
	resources killstore.Resources,
	completed []killstore.Step,
	force bool,
	warnings []protocol.Warning,
) (Result, error) {
	now := session.FormatTimestamp(u.deps.Clock.Now())
	warningCodes := warningCodesOf(warnings)
	receipt, err := u.deps.Store.Mutate(tgt.sessionID, operationID, func(receipt *killstore.Receipt) error {
		receipt.Phase = killstore.PhaseCompleted
		receipt.Resources = resources
		receipt.CompletedSteps = completed
		receipt.PendingStep = nil
		receipt.DeletedAt = &now
		receipt.NameMappingFinalized = false
		receipt.WarningCodes = warningCodes
		receipt.Attempts = appendAttempt(receipt.Attempts, killstore.Attempt{
			AttemptedAt: now, PreviousPhase: killstore.PhaseResourcesDeleted,
			OutcomeCode: CodeKilled, CompletedStep: stepPtr(killstore.StepState),
		})
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	finalized, finalizeWarnings, finalizeErr := u.finalizeName(receipt, force)
	if finalizeErr != nil {
		return Result{}, finalizeErr
	}
	warnings = append(warnings, finalizeWarnings...)
	return Result{Receipt: *finalized, Changed: true, Warnings: warnings, Hints: []protocol.Hint{}}, nil
}

// finalizeName 在 `name lock → kill-audit lock` 下删除旧 name mapping 并置 nameMappingFinalized。
//
// 映射已 absent 或已指向另一个 UUID 时同样允许收尾：那说明 name 已被新 Session 复用，旧回执不能
// 因此永久阻止它。任何不确定都返回错误并保留 completed/nameMappingFinalized:false，让下一次 kill
// 继续，而不是猜一个可删除的对象。
func (u *UseCase) finalizeName(
	receipt *killstore.Receipt,
	force bool,
) (*killstore.Receipt, []protocol.Warning, error) {
	handle, err := u.deps.Locks.Acquire(storage.SessionNameLockResource(receipt.SessionName),
		lock.OperationSessionNameReconcile, receipt.OperationID)
	if err != nil {
		return nil, nil, killIncompleteError(*receipt, force, "NAME_LOCK_UNAVAILABLE")
	}
	absent, stateErr := u.stateAbsent(receipt.SessionID)
	if stateErr != nil {
		_ = u.deps.Locks.Release(handle)
		return nil, nil, stateErr
	}
	if !absent {
		_ = u.deps.Locks.Release(handle)
		return nil, nil, killIncompleteError(*receipt, force, "STATE_PRESENT_BEFORE_NAME_FINALIZE")
	}
	record, readErr := u.deps.Repository.ReadNameRecord(receipt.SessionName)
	if readErr != nil {
		_ = u.deps.Locks.Release(handle)
		return nil, nil, readErr
	}
	if record == nil || record.SessionID == receipt.SessionID {
		if deleteErr := u.deps.Repository.DeleteKilledNameRecord(handle, receipt.SessionName, receipt.SessionID); deleteErr != nil {
			_ = u.deps.Locks.Release(handle)
			return nil, nil, deleteErr
		}
	}
	warnings := []protocol.Warning{}
	updated, updateErr := u.deps.Store.Mutate(receipt.SessionID, receipt.OperationID, func(r *killstore.Receipt) error {
		r.NameMappingFinalized = true
		return nil
	})
	release := u.deps.Locks.Release(handle)
	if !release.Released {
		warnings = append(warnings, warning(WarningLockReleaseFailed,
			"The session was deleted, but its name lock could not be released safely.",
			protocol.Object{"reasonCode": string(release.Reason)}))
	}
	if updateErr != nil {
		return nil, nil, updateErr
	}
	return updated, warnings, nil
}

// killWithoutState 处理“state 已不存在”的 UUID 目标。
//
// 它只凭 non-sensitive 回执收尾：completed 走幂等 retry；resources-deleted 完成 terminal audit；
// prepared/committed-killing 与 state 缺失的组合按 corruption 处理（契约的 state-absent 矩阵）。
func (u *UseCase) killWithoutState(ctx context.Context, sessionID, operationID string, force bool) (Result, error) {
	// 先做只读 lookup：连回执都没有时是“从未存在”，不需要获取任何 mutation 锁，也就不会因为
	// 无法采集自身进程身份把 SESSION_NOT_FOUND 变成别的错误。
	receipt, lookupErr := u.deps.Store.Lookup(sessionID)
	if lookupErr != nil {
		return Result{}, lookupErr
	}
	if receipt == nil {
		return Result{}, notFoundError(sessionID)
	}
	handle, err := u.deps.Locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionKill, operationID)
	if err != nil {
		return Result{}, protocol.FromError(err)
	}
	// 锁内复核：等待锁期间 state 可能被另一个 writer 删除，回执也可能被 cleanup 回收。
	state, readErr := u.deps.Repository.ReadState(sessionID)
	if readErr != nil {
		return Result{}, u.releaseAfterFailure(handle, readErr)
	}
	if state != nil {
		return Result{}, u.releaseAfterFailure(handle, operational(CodeKillInProgress,
			"Session kill is in progress", protocol.Object{"sessionId": sessionID}))
	}
	receipt, lookupErr = u.deps.Store.Lookup(sessionID)
	if lookupErr != nil {
		return Result{}, u.releaseAfterFailure(handle, lookupErr)
	}
	if receipt == nil {
		_ = u.release(handle)
		return Result{}, notFoundError(sessionID)
	}
	switch receipt.Phase {
	case killstore.PhaseCompleted:
		if receipt.NameMappingFinalized {
			releaseWarnings := u.release(handle)
			result, retryErr := u.alreadyKilled(*receipt)
			if retryErr != nil {
				return Result{}, retryErr
			}
			result.Warnings = append(result.Warnings, releaseWarnings...)
			return result, nil
		}
		releaseWarnings := u.release(handle)
		finalized, finalizeWarnings, finalizeErr := u.finalizeName(receipt, force)
		if finalizeErr != nil {
			return Result{}, finalizeErr
		}
		warnings := append(append([]protocol.Warning{}, releaseWarnings...), finalizeWarnings...)
		warnings = append(warnings, warning(WarningLifecycleRecovered,
			"The completed kill was resumed to finalize its name mapping.", nil))
		return Result{Receipt: *finalized, Changed: false, Warnings: warnings, Hints: []protocol.Hint{}}, nil
	case killstore.PhaseResourcesDeleted:
		// diagnostics 与 state unlink 共用目录屏障。掉电可能只保留其中一项删除，因此
		// state 已 absent 也必须在持锁下收敛目录，不能直接发布 completed 跳过 diagnostics。
		if err := u.deps.Locks.AssertOwned(handle); err != nil {
			return Result{}, u.releaseAfterFailure(handle, err)
		}
		statePath, pathErr := u.deps.Repository.StatePath(sessionID)
		if pathErr != nil {
			return Result{}, u.releaseAfterFailure(handle, pathErr)
		}
		if receipt.Target.Kind != killstore.TargetNameReservation {
			if removal := deleteStateDirectory(statePath); removal.Kind != removalDeleted && removal.Kind != removalAbsent {
				return Result{}, u.releaseAfterFailure(handle, killIncompleteError(*receipt, force, removal.Reason))
			}
		}
		releaseWarnings := u.release(handle)
		absent, absentErr := u.stateAbsent(sessionID)
		if absentErr != nil {
			return Result{}, absentErr
		}
		if !absent {
			return Result{}, operational(killstore.CodeCorrupt,
				"The kill receipt claims deleted resources but the session state still exists",
				protocol.Object{"sessionId": sessionID})
		}
		resources := receipt.Resources
		resources.State = killstore.StatusAbsent
		completed := append(append([]killstore.Step{}, receipt.CompletedSteps...), killstore.StepState)
		result, completeErr := u.complete(target{sessionID: sessionID, name: receipt.SessionName},
			receipt.OperationID, resources, completed, force, releaseWarnings)
		if completeErr != nil {
			return Result{}, completeErr
		}
		result.Changed = false
		result.Warnings = append(result.Warnings, warning(WarningLifecycleRecovered,
			"The interrupted kill was resumed to finish its terminal audit.", nil))
		return result, nil
	case killstore.PhasePreparedCapacity:
		if receipt.Target.Kind != killstore.TargetNameReservation {
			_ = u.release(handle)
			return Result{}, operational(killstore.CodeCorrupt,
				"The kill receipt is prepared but its target session state is gone",
				protocol.Object{"sessionId": sessionID})
		}
		// name reservation-only 目标：仍然通过 Reserve 重新证明 claim 归属（live/unknown ⇒
		// SESSION_BUSY），不能直接续用一个可能仍属于存活进程的 prepared reservation。
		adopted, adoptErr := u.adoptReservation(ctx, receipt, handle)
		if adoptErr != nil {
			return Result{}, adoptErr
		}
		if adopted.Kind == killstore.ReserveKindCompleted {
			warnings := u.release(handle)
			result, retryErr := u.alreadyKilled(adopted.Receipt)
			if retryErr != nil {
				return Result{}, retryErr
			}
			result.Warnings = append(result.Warnings, warnings...)
			return result, nil
		}
		return u.finishReservation(adopted.Receipt, handle, force)
	default:
		_ = u.release(handle)
		return Result{}, operational(killstore.CodeCorrupt,
			"The kill receipt is committed but the session state is gone",
			protocol.Object{"sessionId": sessionID})
	}
}

// killReservation 终止一次只有 name reservation、从未发布 state 的创建。
//
// 这是契约里“全部 resources absent”的特例：没有 state 可 CAS 成 killing，回执本身承担 commit。
func (u *UseCase) killReservation(ctx context.Context, name, sessionID, operationID string, force bool) (Result, error) {
	handle, err := u.deps.Locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionKill, operationID)
	if err != nil {
		return Result{}, protocol.FromError(err)
	}
	state, readErr := u.deps.Repository.ReadState(sessionID)
	if readErr != nil {
		return Result{}, u.releaseAfterFailure(handle, readErr)
	}
	if state != nil {
		// reserved-only 窗口已被同名 `new` 收敛出 state：本次不猜归属，让调用方重试。
		return Result{}, u.releaseAfterFailure(handle, operational(CodeKillInProgress,
			"Session creation published its initial state; retry the kill",
			protocol.Object{"sessionId": sessionID}))
	}
	claimToken, tokenErr := u.deps.NewUUID()
	if tokenErr != nil {
		return Result{}, internalError("Kill claim token could not be generated")
	}
	receiptID, receiptErr := u.deps.NewUUID()
	if receiptErr != nil {
		return Result{}, internalError("Kill receipt ID could not be generated")
	}
	reservation, reserveErr := u.deps.Store.Reserve(ctx, killstore.ReserveInput{
		OperationID:       operationID,
		ReceiptID:         receiptID,
		SessionID:         sessionID,
		SessionName:       name,
		Target:            killstore.Target{Kind: killstore.TargetNameReservation},
		PreviousLifecycle: nil,
		StateDigest:       nil,
		ClaimToken:        claimToken,
	})
	if reserveErr != nil {
		return Result{}, u.releaseAfterFailure(handle, reserveErr)
	}
	if reservation.Kind == killstore.ReserveKindCompleted {
		releaseWarnings := u.release(handle)
		result, retryErr := u.alreadyKilled(reservation.Receipt)
		if retryErr != nil {
			return Result{}, retryErr
		}
		result.Warnings = append(result.Warnings, releaseWarnings...)
		return result, nil
	}
	return u.finishReservation(reservation.Receipt, handle, force)
}

// adoptReservation 在持 session lock 时接管一条 prepared/未完成的 name-reservation 回执。
//
// 走同一条 Reserve 路径，因此 live/unknown claim 仍然返回 SESSION_BUSY；只有 claimant 已被证明
// stale 时才换成本次的 operation/claim。回执已是 completed 时由调用方按幂等路径处理。
func (u *UseCase) adoptReservation(ctx context.Context, receipt *killstore.Receipt, handle *lock.Handle) (killstore.Reservation, error) {
	operationID, err := u.deps.NewUUID()
	if err != nil {
		return killstore.Reservation{}, internalError("Kill operation ID could not be generated")
	}
	claimToken, err := u.deps.NewUUID()
	if err != nil {
		return killstore.Reservation{}, internalError("Kill claim token could not be generated")
	}
	receiptID, err := u.deps.NewUUID()
	if err != nil {
		return killstore.Reservation{}, internalError("Kill receipt ID could not be generated")
	}
	reservation, reserveErr := u.deps.Store.Reserve(ctx, killstore.ReserveInput{
		OperationID: operationID,
		ReceiptID:   receiptID,
		SessionID:   receipt.SessionID,
		SessionName: receipt.SessionName,
		Target:      killstore.Target{Kind: killstore.TargetNameReservation},
		ClaimToken:  claimToken,
	})
	if reserveErr != nil {
		return killstore.Reservation{}, u.releaseAfterFailure(handle, reserveErr)
	}
	return reservation, nil
}

// finishReservation 把 reservation-only 目标推进到 completed 并收尾 name 映射。
//
// 所有资源都如实记录成 absent / skipped：没有 storage、没有 runtime artifact、没有进程；唯一需要
// 删除的是 name mapping。
func (u *UseCase) finishReservation(
	receipt killstore.Receipt,
	handle *lock.Handle,
	force bool,
) (Result, error) {
	resources := killstore.Resources{
		Process: killstore.StatusAbsent, Sidecars: killstore.StatusAbsent,
		Storage: killstore.StatusAbsent, Runtime: killstore.StatusAbsent,
		Operations: killstore.StatusAbsent, Config: killstore.StatusAbsent, State: killstore.StatusAbsent,
		WorkspaceBindings: killstore.StatusSkipped,
	}
	completed := []killstore.Step{
		killstore.StepProcess, killstore.StepStorage, killstore.StepRuntime, killstore.StepOperations,
		killstore.StepConfig,
	}
	if receipt.Phase == killstore.PhasePreparedCapacity {
		if _, err := u.deps.Store.Mutate(receipt.SessionID, receipt.OperationID, func(r *killstore.Receipt) error {
			r.Phase = killstore.PhaseCommittedKilling
			return nil
		}); err != nil {
			return Result{}, err
		}
	}
	if _, err := u.deps.Store.Mutate(receipt.SessionID, receipt.OperationID, func(r *killstore.Receipt) error {
		r.Phase = killstore.PhaseResourcesDeleted
		r.Resources = resources
		r.CompletedSteps = completed
		r.PendingStep = stepPtr(killstore.StepState)
		return nil
	}); err != nil {
		return Result{}, err
	}
	absent, absentErr := u.stateAbsent(receipt.SessionID)
	if absentErr != nil {
		return Result{}, absentErr
	}
	if !absent {
		return Result{}, u.releaseAfterFailure(handle, operational(CodeKillInProgress,
			"Session state appeared during the kill; retry", protocol.Object{"sessionId": receipt.SessionID}))
	}
	warnings := u.release(handle)
	completed = append(completed, killstore.StepState)
	result, completeErr := u.complete(target{sessionID: receipt.SessionID, name: receipt.SessionName},
		receipt.OperationID, resources, completed, force, warnings)
	if completeErr != nil {
		return Result{}, completeErr
	}
	return result, nil
}

// alreadyKilled 处理“UUID 已永久删除”的幂等 retry。
//
// 它只更新 retry 计数、时间和 bounded attempt 摘要，不伪造新的 deletion event，也不刷新 deletedAt。
func (u *UseCase) alreadyKilled(receipt killstore.Receipt) (Result, error) {
	updated, err := u.deps.Store.RecordIdempotentRetry(receipt.SessionID, WarningAlreadyKilled)
	if err != nil {
		return Result{}, err
	}
	result := receipt
	if updated != nil {
		result = *updated
	}
	// 幂等 retry 仍要报告“这次删除曾 abort 了哪个 Round”：它是回执里的 durable 事实，不是一次新
	// 的删除事件。
	warnings := append(abortedRoundWarning(result.AbortedRounds),
		warning(WarningAlreadyKilled, "The session was already permanently deleted; nothing was changed.", nil))
	return Result{
		Receipt:  result,
		Changed:  false,
		Warnings: warnings,
		Hints:    []protocol.Hint{},
	}, nil
}

// killingState 构造 killing commit 状态。
func (u *UseCase) killingState(
	previous session.State,
	operationID, receiptID string,
	tgt target,
	resources session.KillResources,
) *session.KillingState {
	meta := *previous.Identity()
	meta.Revision++
	stamp := session.FormatTimestamp(u.deps.Clock.Now())
	if stamp < meta.UpdatedAt {
		stamp = meta.UpdatedAt
	}
	meta.UpdatedAt = stamp
	return &session.KillingState{
		Meta:   meta,
		Status: session.StatusKilling,
		Operation: session.KillOperation{
			Kind:        "kill",
			OperationID: operationID,
			ReceiptID:   receiptID,
			Stage:       session.KillCommitted,
			Target:      tgt.killingTarget(),
			// commit 与 lifecycle 一起把 open Round fence 成 aborting：kill 从此是该 Round 的终态写者，
			// 迟到的 collector complete/clear 只能按 generation 被拒绝。
			ActiveRound: session.AbortingRound(activeRoundOf(previous), operationID),
			Resources:   resources,
		},
		Residuals:    []session.Residual{},
		FailureAudit: failureAuditOf(previous),
	}
}

// killingTarget 把内存计划投影成 durable killing 目标。
//
// candidate 目标不携带 storage：它的 storage 由 candidate plan 重新推导，这样 resume 不会出现
// “两份 storage 证据互相不一致”的情况。
func (t target) killingTarget() session.KillingTarget {
	switch {
	case t.unallocated:
		return session.KillingTarget{Kind: session.KillTargetUnallocated}
	case t.candidate != nil:
		return session.KillingTarget{Kind: session.KillTargetCandidate, Candidate: t.candidate}
	default:
		return session.KillingTarget{
			Kind: session.KillTargetAllocated, Storage: t.storage,
			Run: t.run, StoppedResources: t.stoppedResources,
		}
	}
}

// advanceKilling 推进 killing state 的资源进度与 stage。
func (u *UseCase) advanceKilling(
	handle *lock.Handle,
	current *session.KillingState,
	resources session.KillResources,
	stage session.KillStage,
) (*session.KillingState, error) {
	if current.Operation.Resources == resources && current.Operation.Stage == stage {
		return current, nil
	}
	meta := current.Meta
	meta.Revision++
	stamp := session.FormatTimestamp(u.deps.Clock.Now())
	if stamp < meta.UpdatedAt {
		stamp = meta.UpdatedAt
	}
	meta.UpdatedAt = stamp
	next := &session.KillingState{
		Meta:   meta,
		Status: session.StatusKilling,
		Operation: session.KillOperation{
			Kind:        current.Operation.Kind,
			OperationID: current.Operation.OperationID,
			ReceiptID:   current.Operation.ReceiptID,
			Stage:       stage,
			Target:      current.Operation.Target,
			ActiveRound: current.Operation.ActiveRound,
			Resources:   resources,
		},
		Residuals:    current.Residuals,
		FailureAudit: current.FailureAudit,
	}
	if err := u.deps.Repository.CompareAndSwapState(handle, current.Revision, next); err != nil {
		return nil, err
	}
	return next, nil
}

// incomplete 返回 SESSION_KILL_INCOMPLETE，并尽量带上回执里的真实事实。
func (u *UseCase) incomplete(
	sessionID string,
	force bool,
	completed []killstore.Step,
	pending *killstore.Step,
	reasonCode string,
) error {
	receipt := killstore.Receipt{SessionID: sessionID, CompletedSteps: completed, PendingStep: pending}
	if stored, err := u.deps.Store.Lookup(sessionID); err == nil && stored != nil {
		receipt = *stored
	}
	receipt.CompletedSteps = completed
	receipt.PendingStep = pending
	return killIncompleteError(receipt, force, reasonCode)
}

// assertNameIndex 校验 UUID 目标的 name 索引仍指向它。
func (u *UseCase) assertNameIndex(meta *session.Meta) error {
	record, err := u.deps.Repository.ReadNameRecord(meta.Name)
	if err != nil {
		return err
	}
	if record == nil || record.SessionID != meta.ID || record.CreationOperationID != meta.CreationOperationID {
		return operational(CodeNameIndexCorrupt,
			"Session name index is inconsistent with the durable state",
			protocol.Object{"name": meta.Name, "reason": "state-name-mismatch"})
	}
	return nil
}

// stateAbsent 证明 state 文件不存在。
func (u *UseCase) stateAbsent(sessionID string) (bool, error) {
	state, err := u.deps.Repository.ReadState(sessionID)
	if err != nil {
		return false, err
	}
	return state == nil, nil
}

// release 释放锁；失败降级为 warning（删除已完成，不能被锁清理问题伪装成失败）。
func (u *UseCase) release(handle *lock.Handle) []protocol.Warning {
	release := u.deps.Locks.Release(handle)
	if release.Released {
		return nil
	}
	return []protocol.Warning{warning(WarningLockReleaseFailed,
		"The session was deleted, but its mutation lock could not be released safely.",
		protocol.Object{"reasonCode": string(release.Reason)})}
}

// releaseAfterFailure 释放锁并保留原始失败原因（锁失败只作为次生 details）。
//
// 成功路径末尾（state 删除之后）已经主动释放过 session 锁；那时的收尾失败不能再释放一次，
// 否则会把“锁已释放”误报成 OWNER_MISMATCH。这里先用 AssertOwned 判断锁是否仍属于本 handle。
func (u *UseCase) releaseAfterFailure(handle *lock.Handle, primary error) error {
	if err := u.deps.Locks.AssertOwned(handle); err != nil {
		return primary
	}
	release := u.deps.Locks.Release(handle)
	if release.Released {
		return primary
	}
	if pe := protocol.FromError(primary); pe != nil {
		pe.Details["unreleasedLock"] = "session"
		pe.Details["lockReleaseReason"] = string(release.Reason)
	}
	return primary
}

// internalError 构造不泄露内部细节的 internal 错误。
func internalError(message string) *protocol.Error {
	return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, message, nil)
}

// notFoundError 构造稳定“目标不存在”错误。
func notFoundError(selector string) *protocol.Error {
	return operational(CodeNotFound, "Session was not found", protocol.Object{"selector": selector})
}

// isCancelled 在写 killing 之前检查取消：取消不能留下半提交的删除。
func isCancelled(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return protocol.Wrap(err, protocol.CategoryOperational, CodeCancelled, "Command was cancelled", nil)
	}
	return nil
}

// warning 构造一条 warning，details 为空时不输出。
func warning(code, message string, details protocol.Object) protocol.Warning {
	item := protocol.Warning{Code: code, Message: message}
	if len(details) > 0 {
		item.Details = details
	}
	return item
}

// warningCodesOf 投影 warning code 列表（不含消息正文）。
func warningCodesOf(warnings []protocol.Warning) []string {
	seen := map[string]struct{}{}
	codes := []string{}
	for _, item := range warnings {
		if _, exists := seen[item.Code]; exists {
			continue
		}
		seen[item.Code] = struct{}{}
		codes = append(codes, item.Code)
	}
	if len(codes) > killstore.MaxWarningCodes {
		codes = codes[:killstore.MaxWarningCodes]
	}
	return codes
}

// appendAttempt 追加 bounded attempt 摘要。
func appendAttempt(attempts []killstore.Attempt, attempt killstore.Attempt) []killstore.Attempt {
	next := append(append([]killstore.Attempt{}, attempts...), attempt)
	if len(next) > killstore.MaxAttempts {
		next = next[len(next)-killstore.MaxAttempts:]
	}
	return next
}
