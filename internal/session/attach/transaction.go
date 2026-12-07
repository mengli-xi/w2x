package attach

import (
	"sort"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// PlannedResult 是一次 attachment 事务的结论。
type PlannedResult struct {
	// Executed 为 false 表示锁内确认无需 mutation（例如 detach 找不到绑定）。
	Executed bool
	// RecoveredPrevious 表示本命令先收敛了上一条 pending journal。
	RecoveredPrevious bool
	// RecoveredCurrent 表示本次事务在写入失败后于同一次调用内收敛。
	RecoveredCurrent bool
}

// Coordinator 实现 bounded exact-final attachment 事务。
//
// 锁序固定为 `attachments lock → 按 UUID 排序的 session locks`。取得 attachments 锁之后仍可能
// 有界等待后续 session 锁（`lock.Acquire` 先拿排队闸门，再在 `lock.DefaultWaitBudget` 内有界重试），
// 这个顺序不会死锁：所有进程都按同一个固定顺序获取，没有“先拿 session 锁再去要 attachments 锁”的
// 反向路径。持锁期间只做文件/state I/O，不做 HTTP 或全量 workspace 扫描。所有 final state/binding
// 写入都是“重放最终目标”，因此同一 journal 可以安全重复执行。
type Coordinator struct {
	deps Deps
}

// Reconcile 无 pending 时只读检查稳定窗口；否则在 attachments 锁下重查并收敛。
func (c *Coordinator) Reconcile(operationID string) (bool, error) {
	// 两次相同 stable epoch 且都无 journal 才能走只读路径。Observe 的跨文件读取可能撞上 writer，
	// 不把这种瞬时组合报成 corrupt：异常或变化都回到锁内重查。后续 mutation 的 exact fence 不变。
	before, err := c.deps.Registry.Observe()
	if err == nil && !before.HasPending() {
		after, readErr := c.deps.Registry.Observe()
		if readErr == nil && !after.HasPending() && before.StableValue() == after.StableValue() {
			return false, nil
		}
	}
	global, err := c.deps.Locks.Acquire(storage.AttachmentsLockResource(),
		lock.OperationAttachmentReconcile, operationID)
	if err != nil {
		return false, protocol.FromError(err)
	}
	recovered, reconcileErr := c.reconcileLocked(global)
	releaseFailure := c.releaseGlobal(global)
	if reconcileErr != nil {
		return false, reconcileErr
	}
	if releaseFailure != nil {
		return recovered, releaseFailure
	}
	return recovered, nil
}

// PendingInvolves 判断 pending journal 是否涉及某个 Session。
//
// 它只读 epoch/journal：调用方通常正持有该 Session 的锁，因此这里不能反过来再取 attachment
// 或 session 锁。
func (c *Coordinator) PendingInvolves(sessionID string) (bool, error) {
	observation, err := c.deps.Registry.Observe()
	if err != nil {
		return false, err
	}
	if observation.Journal != nil {
		for _, entry := range observation.Journal.Sessions {
			if entry.SessionID == sessionID {
				return true, nil
			}
		}
	}
	return observation.Epoch != nil && observation.Epoch.Phase == workspace.PhaseMutating, nil
}

// ExecutePlanned 在 attachments 锁内先 reconcile，再按 planner 决定是否发布新事务。
//
// planner 返回 nil 表示锁内确认无需 mutation；underLock 在 journal 与会话锁都已取得后复核
// 准入（lifecycle/marker），因此并发 writer 无法在规划与发布之间改变前提。
func (c *Coordinator) ExecutePlanned(
	operationID string,
	operation lock.Operation,
	planner func() (*workspace.Journal, error),
	underLock func(*workspace.Journal) error,
) (PlannedResult, error) {
	global, err := c.deps.Locks.Acquire(storage.AttachmentsLockResource(), operation, operationID)
	if err != nil {
		return PlannedResult{}, protocol.FromError(err)
	}
	result, sessionLocks, primary := c.executePlannedLocked(global, operationID, operation, planner, underLock)
	releaseFailures := c.releaseReverse(sessionLocks)
	globalFailure := c.releaseGlobal(global)
	if primary != nil {
		return result, attachReleaseDetails(primary, releaseFailures)
	}
	if globalFailure != nil {
		return result, globalFailure
	}
	if len(releaseFailures) > 0 {
		return result, protocol.NewError(protocol.CategoryOperational, CodeTransactionIncomplete,
			"Attachment transaction completed, but its mutation locks could not be released safely",
			protocol.Object{"releases": releaseFailureObjects(releaseFailures)})
	}
	return result, nil
}

// executePlannedLocked 是 ExecutePlanned 的临界区实现。
//
// 返回值里的 sessionLocks 交给调用方逆序释放：中途失败时也必须释放已取得的锁。
func (c *Coordinator) executePlannedLocked(
	global *lock.Handle,
	operationID string,
	operation lock.Operation,
	planner func() (*workspace.Journal, error),
	underLock func(*workspace.Journal) error,
) (PlannedResult, []*lock.Handle, error) {
	recoveredPrevious, err := c.reconcileLocked(global)
	if err != nil {
		return PlannedResult{}, nil, err
	}
	if err := c.assertOwned(global, nil); err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, nil, err
	}
	journal, err := planner()
	if err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, nil, err
	}
	if journal == nil {
		// 锁内确认无需 mutation（detach 找不到 binding、attach 已在 exact 状态）。
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, nil, nil
	}
	if journal.OperationID != operationID {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, nil,
			workspace.RecoveryFailedError("journal-operation-mismatch")
	}
	sessionLocks, err := c.acquireSessionLocks(*journal, operation)
	if err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	if underLock != nil {
		if err := underLock(journal); err != nil {
			return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
		}
	}
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	if err := c.assertExpectedBase(*journal); err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	observation, err := c.deps.Registry.Observe()
	if err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	if observation.HasPending() {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks,
			workspace.RecoveryFailedError("pending-transaction")
	}
	baseEpoch := observation.StableValue()
	oddValue, err := workspace.AddEpoch(baseEpoch, 1)
	if err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	odd := workspace.MutatingEpoch(oddValue, operationID)
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	if err := c.deps.Registry.WriteEpochGuarded(odd, observation.Epoch == nil, func() error { return c.assertOwned(global, sessionLocks) }); err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	plannedBytes, err := workspace.JournalBytes(*journal)
	if err != nil {
		return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
	}
	publishedRecovered := false
	if err := c.deps.Registry.CreateJournalGuarded(*journal, func() error {
		if err := c.assertOwned(global, sessionLocks); err != nil {
			return err
		}
		// temp 写入窗口结束后再核对 durable odd；no-replace 只保证 journal 目标不被覆盖，
		// 不能替代 epoch/expected 前提。任何不一致都停在首个 final 写入之前。
		current, err := c.deps.Registry.Observe()
		if err != nil {
			return err
		}
		if current.Epoch == nil || current.Epoch.Phase != workspace.PhaseMutating ||
			current.Epoch.Epoch != oddValue || current.Epoch.OperationID == nil ||
			*current.Epoch.OperationID != operationID || current.Journal != nil {
			return workspace.RecoveryFailedError("journal-publication-precondition")
		}
		return c.assertExpectedBase(*journal)
	}); err != nil {
		// Odd epoch 已 durable、journal 发布未确认：只有复读到“正是计划的那一份”才允许继续。
		observed, observedBytes, readErr := c.deps.Registry.ReadJournal()
		if readErr != nil || observed == nil || !workspace.JournalEqual(observedBytes, plannedBytes) {
			if readErr != nil {
				return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, readErr
			}
			return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, err
		}
		if confirmErr := c.deps.Registry.ConfirmJournal(*journal, func() error { return c.assertOwned(global, sessionLocks) }); confirmErr != nil {
			return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks, confirmErr
		}
		publishedRecovered = true
	}
	recoveredCurrent := publishedRecovered
	if err := c.completePublished(*journal, baseEpoch, global, sessionLocks); err != nil {
		// 发布之后的任何写入/删除/barrier 失败都立即按 exact-final 语义收敛一次。
		if recoveryErr := c.recoverPublished(*journal, baseEpoch, global, sessionLocks); recoveryErr != nil {
			code := CodeTransactionIncomplete
			if journal.Kind == workspace.KindKillCommit {
				// kill-commit 已经越过不可逆的 killing commit：必须以 kill 的 incomplete 码返回。
				code = "SESSION_KILL_INCOMPLETE"
			}
			return PlannedResult{RecoveredPrevious: recoveredPrevious}, sessionLocks,
				protocol.Wrap(recoveryErr, protocol.CategoryOperational, code,
					"Workspace attachment transaction is incomplete and must be retried", nil)
		}
		recoveredCurrent = true
	}
	return PlannedResult{
		Executed:          true,
		RecoveredPrevious: recoveredPrevious,
		RecoveredCurrent:  recoveredCurrent,
	}, sessionLocks, nil
}

// reconcileLocked 在持 attachments 锁时收敛 pending journal。
//
// 规则固定：stable + 无 journal 是正常状态；odd + 无 journal 只可能发生在首个 state/binding
// 写入前或 final 验证 + journal 删除后，直接推进 even；odd + journal 则按 journal 重放。
func (c *Coordinator) reconcileLocked(global *lock.Handle) (bool, error) {
	observation, err := c.deps.Registry.Observe()
	if err != nil {
		return false, err
	}
	if observation.Epoch == nil || observation.Epoch.Phase == workspace.PhaseStable {
		return false, nil
	}
	nextValue, err := workspace.AddEpoch(observation.Epoch.Epoch, 1)
	if err != nil {
		return false, err
	}
	if observation.Journal == nil {
		if err := c.assertOwned(global, nil); err != nil {
			return false, err
		}
		if err := c.deps.Registry.WriteEpochGuarded(workspace.StableEpoch(nextValue), false, func() error { return c.assertOwned(global, nil) }); err != nil {
			return false, err
		}
		return true, nil
	}
	if observation.Epoch.OperationID == nil || *observation.Epoch.OperationID != observation.Journal.OperationID {
		return false, workspace.RecoveryFailedError("epoch-journal-operation-mismatch")
	}
	sessionLocks, err := c.acquireSessionLocks(*observation.Journal, lock.OperationAttachmentReconcile)
	if err != nil {
		return false, err
	}
	replayed := c.replayLocked(global, *observation.Journal, observation.JournalBytes, sessionLocks, nextValue)
	releaseFailures := c.releaseReverse(sessionLocks)
	if replayed != nil {
		return false, attachReleaseDetails(replayed, releaseFailures)
	}
	if len(releaseFailures) > 0 {
		return false, workspace.RecoveryFailedError("reconcile-lock-release")
	}
	return true, nil
}

// replayLocked 重放 journal 并在成功后删除它、推进 even epoch。
func (c *Coordinator) replayLocked(
	global *lock.Handle,
	journal workspace.Journal,
	expectedBytes []byte,
	sessionLocks []*lock.Handle,
	nextValue int64,
) error {
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return err
	}
	observed, observedBytes, err := c.deps.Registry.ReadJournal()
	if err != nil {
		return err
	}
	if observed == nil || !workspace.JournalEqual(observedBytes, expectedBytes) {
		return workspace.RecoveryFailedError("journal-changed-during-reconcile")
	}
	if err := c.deps.Registry.ConfirmJournal(journal, func() error { return c.assertOwned(global, sessionLocks) }); err != nil {
		return err
	}
	if err := c.applyAndVerify(journal, global, sessionLocks); err != nil {
		return err
	}
	if err := c.deps.Registry.RemoveJournal(); err != nil {
		return err
	}
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return err
	}
	return c.deps.Registry.WriteEpochGuarded(workspace.StableEpoch(nextValue), false, func() error { return c.assertOwned(global, sessionLocks) })
}

// completePublished 把已发布 journal 的 final state/binding 写完并收尾 seqlock。
func (c *Coordinator) completePublished(
	journal workspace.Journal,
	baseEpoch int64,
	global *lock.Handle,
	sessionLocks []*lock.Handle,
) error {
	if err := c.applyAndVerify(journal, global, sessionLocks); err != nil {
		return err
	}
	if err := c.deps.Registry.RemoveJournal(); err != nil {
		return err
	}
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return err
	}
	nextValue, err := workspace.AddEpoch(baseEpoch, 2)
	if err != nil {
		return err
	}
	return c.deps.Registry.WriteEpochGuarded(workspace.StableEpoch(nextValue), false, func() error { return c.assertOwned(global, sessionLocks) })
}

// recoverPublished 对“本命令刚发布”的事务做一次幂等收敛。
//
// 只接受本事务的 exact odd/journal 或它的 exact stable 完成；任何第三种 epoch/journal 组合都
// 返回 recovery failure，不重复猜测 state write phase。
func (c *Coordinator) recoverPublished(
	journal workspace.Journal,
	baseEpoch int64,
	global *lock.Handle,
	sessionLocks []*lock.Handle,
) error {
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return err
	}
	expectedOdd, err := workspace.AddEpoch(baseEpoch, 1)
	if err != nil {
		return err
	}
	expectedEven, err := workspace.AddEpoch(baseEpoch, 2)
	if err != nil {
		return err
	}
	observation, err := c.deps.Registry.Observe()
	if err != nil {
		return err
	}
	if observation.Epoch != nil && observation.Epoch.Phase == workspace.PhaseStable &&
		observation.Epoch.Epoch == expectedEven && observation.Journal == nil {
		return nil
	}
	if observation.Epoch == nil || observation.Epoch.Phase != workspace.PhaseMutating ||
		observation.Epoch.Epoch != expectedOdd ||
		observation.Epoch.OperationID == nil || *observation.Epoch.OperationID != journal.OperationID {
		return workspace.RecoveryFailedError("recover-epoch")
	}
	if observation.Journal != nil {
		if observation.Journal.OperationID != journal.OperationID || observation.Journal.Kind != journal.Kind {
			return workspace.RecoveryFailedError("recover-journal")
		}
		expectedBytes, err := workspace.JournalBytes(journal)
		if err != nil {
			return err
		}
		if !workspace.JournalEqual(observation.JournalBytes, expectedBytes) {
			return workspace.RecoveryFailedError("recover-journal-content")
		}
		if err := c.deps.Registry.ConfirmJournal(journal, func() error { return c.assertOwned(global, sessionLocks) }); err != nil {
			return err
		}
		if err := c.applyAndVerify(*observation.Journal, global, sessionLocks); err != nil {
			return err
		}
		if err := c.deps.Registry.RemoveJournal(); err != nil {
			return err
		}
	}
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return err
	}
	return c.deps.Registry.WriteEpochGuarded(workspace.StableEpoch(expectedEven), false, func() error { return c.assertOwned(global, sessionLocks) })
}

// applyAndVerify 按稳定顺序写入 final session state 与 forward binding，并重读验证。
func (c *Coordinator) applyAndVerify(
	journal workspace.Journal,
	global *lock.Handle,
	sessionLocks []*lock.Handle,
) error {
	states, err := journal.DecodedStates()
	if err != nil {
		return err
	}
	handles := handlesBySession(sessionLocks)
	order := make([]int, len(journal.Sessions))
	for index := range order {
		order[index] = index
	}
	sort.SliceStable(order, func(left, right int) bool {
		return journal.Sessions[order[left]].SessionID < journal.Sessions[order[right]].SessionID
	})
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return err
	}
	for _, index := range order {
		if err := c.applySession(journal.Sessions[index], states[index], handles); err != nil {
			return err
		}
	}
	bindings := append([]workspace.JournalBinding(nil), journal.Bindings...)
	sort.SliceStable(bindings, func(left, right int) bool {
		return bindings[left].WorkspaceHash < bindings[right].WorkspaceHash
	})
	for _, binding := range bindings {
		if err := c.applyBinding(binding); err != nil {
			return err
		}
	}
	if err := c.assertOwned(global, sessionLocks); err != nil {
		return err
	}
	return c.assertFinal(journal, states)
}

// applySession 把单个 Session 收敛到 final state。
//
// 只接受 current == expected（写 final）或 current == final（no-op）；任何第三种 revision/digest
// 都返回 recovery failure，不覆盖别人的合法 mutation。
func (c *Coordinator) applySession(
	entry workspace.JournalSession,
	final session.State,
	handles map[string]*lock.Handle,
) error {
	if final == nil || final.Identity().ID != entry.SessionID {
		return workspace.RecoveryFailedError("final-state-identity")
	}
	current, err := c.deps.Repository.ReadState(entry.SessionID)
	if err != nil {
		return err
	}
	if current == nil {
		return workspace.RecoveryFailedError("final-state-absent")
	}
	digest, err := workspace.DigestOfState(current)
	if err != nil {
		return err
	}
	if digest == entry.Final.StateDigest {
		return nil
	}
	if digest != entry.Expected.StateDigest || current.Identity().Revision != entry.Expected.Revision {
		return workspace.RecoveryFailedError("state-not-at-expected")
	}
	handle := handles[entry.SessionID]
	if handle == nil {
		return workspace.RecoveryFailedError("session-lock-missing")
	}
	return c.deps.Repository.CompareAndSwapState(handle, entry.Expected.Revision, final)
}

// applyBinding 把单个 forward binding 收敛到 final 内容。
func (c *Coordinator) applyBinding(entry workspace.JournalBinding) error {
	canonical := workspace.Canonical{Path: entry.WorkspacePath, Hash: entry.WorkspaceHash}
	current, err := c.deps.Bindings.Read(canonical)
	if err != nil {
		return err
	}
	digest, err := workspace.BindingDigest(current)
	if err != nil {
		return err
	}
	if digestEqual(digest, entry.FinalBindingDigest) {
		return nil
	}
	if !digestEqual(digest, entry.ExpectedBindingDigest) {
		return workspace.RecoveryFailedError("binding-not-at-expected")
	}
	if entry.FinalBinding == nil {
		return c.deps.Bindings.Remove(canonical)
	}
	return c.deps.Bindings.Write(*entry.FinalBinding)
}

// assertExpectedBase 要求所有对象仍是 journal 记录的 expected 版本。
func (c *Coordinator) assertExpectedBase(journal workspace.Journal) error {
	states, err := journal.DecodedStates()
	if err != nil {
		return err
	}
	for index, entry := range journal.Sessions {
		final := states[index]
		if final == nil || final.Identity().ID != entry.SessionID ||
			final.Identity().Revision != entry.Final.Revision {
			return workspace.RecoveryFailedError("planned-final-state")
		}
		digest, err := workspace.DigestOfState(final)
		if err != nil {
			return err
		}
		if digest != entry.Final.StateDigest {
			return workspace.RecoveryFailedError("planned-final-digest")
		}
		current, err := c.deps.Repository.ReadState(entry.SessionID)
		if err != nil {
			return err
		}
		if current == nil {
			return workspace.RecoveryFailedError("state-absent")
		}
		currentDigest, err := workspace.DigestOfState(current)
		if err != nil {
			return err
		}
		if currentDigest != entry.Expected.StateDigest ||
			current.Identity().Revision != entry.Expected.Revision {
			return workspace.RecoveryFailedError("state-changed-before-publish")
		}
	}
	for _, entry := range journal.Bindings {
		canonical := workspace.Canonical{Path: entry.WorkspacePath, Hash: entry.WorkspaceHash}
		current, err := c.deps.Bindings.Read(canonical)
		if err != nil {
			return err
		}
		digest, err := workspace.BindingDigest(current)
		if err != nil {
			return err
		}
		if !digestEqual(digest, entry.ExpectedBindingDigest) {
			return workspace.RecoveryFailedError("binding-changed-before-publish")
		}
	}
	return nil
}

// assertFinal 重读并验证所有 final digest。
func (c *Coordinator) assertFinal(journal workspace.Journal, states []session.State) error {
	for index, entry := range journal.Sessions {
		current, err := c.deps.Repository.ReadState(entry.SessionID)
		if err != nil {
			return err
		}
		if current == nil || states[index] == nil {
			return workspace.RecoveryFailedError("final-state-absent")
		}
		digest, err := workspace.DigestOfState(current)
		if err != nil {
			return err
		}
		if digest != entry.Final.StateDigest {
			return workspace.RecoveryFailedError("final-state-not-verified")
		}
	}
	for _, entry := range journal.Bindings {
		canonical := workspace.Canonical{Path: entry.WorkspacePath, Hash: entry.WorkspaceHash}
		current, err := c.deps.Bindings.Read(canonical)
		if err != nil {
			return err
		}
		digest, err := workspace.BindingDigest(current)
		if err != nil {
			return err
		}
		if !digestEqual(digest, entry.FinalBindingDigest) {
			return workspace.RecoveryFailedError("final-binding-not-verified")
		}
	}
	return nil
}

// acquireSessionLocks 按 UUID 排序获取 session 锁。
//
// 它不是“非阻塞”：每把锁都要先排该资源的跨进程闸门，并在有界预算（默认 10 秒）内等待，
// 因此这里可能在持有 attachments 锁时等后续 session 锁。这是安全的，因为锁序固定为
// attachments → 按 UUID 排序的 session 锁，没有任何路径反向获取；等待本身也受命令 ctx 取消。
// 失败时已取得的 handle 由调用方逆序释放。
func (c *Coordinator) acquireSessionLocks(
	journal workspace.Journal,
	operation lock.Operation,
) ([]*lock.Handle, error) {
	ids := make([]string, 0, len(journal.Sessions))
	for _, entry := range journal.Sessions {
		ids = append(ids, entry.SessionID)
	}
	sort.Strings(ids)
	handles := make([]*lock.Handle, 0, len(ids))
	for _, sessionID := range ids {
		if sessionID == "" {
			continue
		}
		handle, err := c.deps.Locks.Acquire(storage.SessionLockResource(sessionID),
			operation, journal.OperationID)
		if err != nil {
			return handles, protocol.FromError(err)
		}
		handles = append(handles, handle)
	}
	return handles, nil
}

// assertOwned 在 effect 边界复核所有锁仍属于本次调用。
func (c *Coordinator) assertOwned(global *lock.Handle, sessionLocks []*lock.Handle) error {
	if global != nil {
		if err := c.deps.Locks.AssertOwned(global); err != nil {
			return protocol.FromError(err)
		}
	}
	for _, handle := range sessionLocks {
		if err := c.deps.Locks.AssertOwned(handle); err != nil {
			return protocol.FromError(err)
		}
	}
	return nil
}

// releaseReverse 逆序释放 session 锁并收集失败。
func (c *Coordinator) releaseReverse(handles []*lock.Handle) []lock.ReleaseResult {
	failures := make([]lock.ReleaseResult, 0, len(handles))
	for index := len(handles) - 1; index >= 0; index-- {
		result := c.deps.Locks.Release(handles[index])
		if !result.Released {
			failures = append(failures, result)
		}
	}
	return failures
}

// releaseGlobal 释放 attachments 锁；失败返回稳定错误。
func (c *Coordinator) releaseGlobal(global *lock.Handle) error {
	result := c.deps.Locks.Release(global)
	if result.Released {
		return nil
	}
	return protocol.NewError(protocol.CategoryOperational, CodeLockReleaseFailed,
		"Attachment mutation lock could not be released safely",
		protocol.Object{"reasonCode": string(result.Reason)})
}

// attachReleaseDetails 把次生锁释放失败写进主错误 details，不改变主错误 code。
func attachReleaseDetails(primary error, failures []lock.ReleaseResult) error {
	if len(failures) == 0 {
		return primary
	}
	pe := protocol.FromError(primary)
	if pe == nil {
		return primary
	}
	pe.Details["unreleasedLocks"] = releaseFailureObjects(failures)
	return pe
}

// releaseFailureObjects 把释放失败投影成安全 details。
func releaseFailureObjects(failures []lock.ReleaseResult) []protocol.Object {
	items := make([]protocol.Object, 0, len(failures))
	for _, failure := range failures {
		items = append(items, protocol.Object{"reasonCode": string(failure.Reason)})
	}
	return items
}

// handlesBySession 建立 sessionID → handle 索引。
func handlesBySession(handles []*lock.Handle) map[string]*lock.Handle {
	indexed := make(map[string]*lock.Handle, len(handles))
	for _, handle := range handles {
		indexed[handle.Resource.SessionID] = handle
	}
	return indexed
}

// digestEqual 比较两个可为 null 的 digest。
func digestEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
