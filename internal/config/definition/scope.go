package definition

import (
	"context"

	"w2x/internal/config/managed"
	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/whistle/control"
)

// content 是一次 scope 的 canonical 内容与它所属的持久化入口。
//
// 它把 Session/Record 两种 scope 的差异收敛到一处：上层 mutation 只需要读 rules/values 与 revision，
// 发布时再按 scope 选择 store 的入口。head 用于“内容没变但还有清理义务”的幂等收尾。
type content struct {
	// sessionID 是所属 Session UUID。
	sessionID string
	// recordName 为空表示 Session scope。
	recordName string
	// rulesRevision 是当前 desired Rule revision。
	rulesRevision int
	// valuesRevision 是当前 desired Value 快照 revision。
	valuesRevision int
	// rules 是 canonical RuleSet。
	rules rules.Set
	// values 是 canonical ValueSet。
	values values.Set
	// sessionHead 在 Session scope 且 HEAD 存在时非空。
	sessionHead *store.SessionHead
	// recordHead 在 Record scope 时非空。
	recordHead *store.RecordHead
	// recordDefinition 在 Record scope 时非空。
	recordDefinition *store.RecordDefinition
}

// hasPending 表示 desired 与最后一次已验证物化组合不同。
func (c content) hasPending() bool {
	if c.sessionHead != nil {
		return c.sessionHead.Materialized == nil || !c.sessionHead.Desired.Equal(*c.sessionHead.Materialized)
	}
	if c.recordHead != nil && c.recordHead.ActiveRound != nil {
		materialized := c.recordHead.ActiveRound.Materialized
		return materialized == nil || !c.recordHead.Desired.Equal(*materialized)
	}
	return false
}

// loadContent 读取目标 scope 的 canonical 内容。
//
// Session scope：没有 HEAD 的检查点 1 Session 按虚拟 `{0,0}` 空组合处理（ADR 0017 工程默认）。
// Record scope：不存在返回 RECORD_NOT_FOUND；Record HEAD 的 activeRound 必须与 Session 指针一致，
// 不一致说明两个权威源对“这一轮是否还生效”给出不同答案，必须 fail closed。
func (u *UseCase) loadContent(state sessionState, recordName string) (content, error) {
	sessionID := state.Identity().ID
	if recordName == "" {
		current, err := u.deps.Store.ReadSessionCurrent(sessionID)
		if err != nil {
			return content{}, err
		}
		loaded := content{
			sessionID:      sessionID,
			rulesRevision:  current.Desired.RulesRevision,
			valuesRevision: current.Desired.ValuesRevision,
			rules:          current.Desired.Rules,
			values:         current.Desired.Values,
		}
		if current.HasHead {
			head := current.Head
			loaded.sessionHead = &head
		}
		return loaded, nil
	}
	snapshot, err := u.deps.Store.ReadRecordSnapshot(sessionID, recordName)
	if err != nil {
		return content{}, err
	}
	if snapshot == nil {
		return content{}, recordNotFoundError(recordName)
	}
	if err := validateRecordRoundAlignment(state, snapshot); err != nil {
		return content{}, err
	}
	head := snapshot.Current.Head
	definition := snapshot.Definition
	return content{
		sessionID:        sessionID,
		recordName:       recordName,
		rulesRevision:    head.Desired.RulesRevision,
		valuesRevision:   head.Desired.ValuesRevision,
		rules:            snapshot.Current.Desired.Rules,
		values:           snapshot.Current.Desired.Values,
		recordHead:       &head,
		recordDefinition: &definition,
	}, nil
}

// validateCandidate 在本地 commit 与任何 Whistle effect 之前校验候选组合。
//
// 它做两件事：渲染目标 scope 的完整 managed 正文（相对值引用展开、marker、排序），再按 Whistle
// 2.10.9 的 3 MiB encoded form 上限预检。顺序很重要：超限必须在发布 revision 之前失败，否则
// HEAD 会留下一个永远无法物化的 pending。
func validateCandidate(recordName string, ruleSet rules.Set, valueSet values.Set) error {
	var (
		body     string
		listName string
		err      error
	)
	if recordName == "" {
		listName = control.ManagedSessionListName
		body, err = managed.RenderSessionBody(ruleSet, valueSet)
	} else {
		listName = control.ManagedRecordActiveListName
		body, err = managed.RenderRecordBody(ruleSet, valueSet, recordName)
	}
	if err != nil {
		return err
	}
	if failure := control.CheckManagedListForm(listName, body); failure != nil {
		return managedFormLimitError(failure.Limit, failure.Maximum, failure.Actual)
	}
	return nil
}

// appendRules 发布新的 Rule revision 并返回 mutation 后的 revision。
func (u *UseCase) appendRules(
	current *mutation,
	recordName string,
	next rules.Set,
	meta store.RevisionMeta,
) (store.AppendResult, error) {
	if recordName == "" {
		return u.deps.Store.AppendSessionRules(current.sessionID, next, meta, current.lock)
	}
	return u.deps.Store.AppendRecordRules(current.sessionID, recordName, next, meta, current.lock)
}

// appendValues 发布新的 Value 快照并返回 mutation 后的 revision。
func (u *UseCase) appendValues(
	current *mutation,
	recordName string,
	next values.Set,
	meta store.RevisionMeta,
) (store.AppendResult, error) {
	if recordName == "" {
		return u.deps.Store.AppendSessionValues(current.sessionID, next, meta, current.lock)
	}
	return u.deps.Store.AppendRecordValues(current.sessionID, recordName, next, meta, current.lock)
}

// reconcileRunning 在 running Session 的 mutation 前收敛 pending 并检查 drift。
//
// 三个分支：
//   - Session scope：收敛既可证明的 pending，再校验 drift；
//   - active Record scope（本轮正持有 active 指针）：同样先收敛该 Record 的 pending 与 drift；
//   - 其他（stopped Session、idle Record）：不访问 Whistle，变更只推进本地 desired。
func (u *UseCase) reconcileRunning(ctx context.Context, current *mutation, recordName string) error {
	running, ok := current.state.(*session.RunningState)
	if !ok {
		return nil
	}
	if recordName != "" && !recordHasOpenRound(running, recordName) {
		return nil
	}
	// 在线 effect 之前复用完整身份与能力证明；端口仍在监听不代表它还是本次运行实例。
	if err := u.deps.Runtime.EnsureHealthy(ctx, running.ID); err != nil {
		return err
	}
	port, err := runningPort(current.state)
	if err != nil {
		return err
	}
	if recordName == "" {
		return u.deps.Materializer.ReconcileRunningMutation(ctx, current.materializeInput(port))
	}
	return u.deps.Materializer.ReconcileRecordMutation(ctx, current.recordMaterializeInput(port, recordName))
}

// materializeRunning 在本地 commit 之后把 desired 写入 Whistle 并 read-back。
//
// 与 reconcileRunning 使用同一组分支：只有 Session scope 与 active Record scope 有 runtime artifact。
func (u *UseCase) materializeRunning(ctx context.Context, current *mutation, recordName string) error {
	running, ok := current.state.(*session.RunningState)
	if !ok {
		return nil
	}
	port, err := runningPort(current.state)
	if err != nil {
		return err
	}
	if recordName == "" {
		return u.deps.Materializer.MaterializeSessionDesired(ctx, current.materializeInput(port))
	}
	if !recordHasOpenRound(running, recordName) {
		return nil
	}
	return u.deps.Materializer.MaterializeRecordDesired(ctx, current.recordMaterializeInput(port, recordName))
}

// validateRecordRoundAlignment 校验 Record HEAD 的 activeRound 与 Session 指针指向同一轮。
//
// 三种可证明的组合：
//   - 两者都 idle；
//   - 两者指向同一 roundId（active/registering）；
//   - Session 已取得 completing/aborting fence，而 Record HEAD 已经恢复 idle（撤销动作已完成）。
//
// 其他组合说明两个权威源不一致：读取方不能挑一个当作“大概是这个”，必须 fail closed。
func validateRecordRoundAlignment(state sessionState, snapshot *store.RecordSnapshot) error {
	pointer := activeRoundForRecord(state, snapshot.Definition.Name)
	head := snapshot.Current.Head.ActiveRound
	switch {
	case head == nil && pointer == nil:
		return nil
	case head != nil && pointer != nil && head.RoundID == pointer.RoundID:
		return nil
	case head == nil && pointer != nil &&
		(pointer.Phase == session.RoundPhaseCompleting || pointer.Phase == session.RoundPhaseAborting):
		return nil
	default:
		return canonicalInvalidError(snapshot.Definition.Name, "ACTIVE_ROUND_MISMATCH")
	}
}

// finishCleanupObligation 在内容 no-op 时完成上次崩溃留下的 Value 快照退休义务。
//
// 重发同一 HEAD 不会推进任何 revision；store 会先删除 `valueCleanupPending` 里的精确编号，再写回
// 不带标记的 HEAD。没有义务时不产生任何写入。
//
// HEAD 必须在这里重新读取，不能用调用方手里的 `loaded`：那是 reconcile 之前的快照，而 reconcile 可能
// 刚刚把 materialized 推进到 desired 并发布了新 HEAD。重发旧快照会把那次收敛写回旧值，让已经确认的
// 物化退回 pending，下一次 mutation 又要重新写一遍 Whistle。
func (u *UseCase) finishCleanupObligation(current *mutation, loaded content) error {
	if loaded.recordName == "" {
		session, err := u.deps.Store.ReadSessionCurrent(loaded.sessionID)
		if err != nil {
			return err
		}
		if !session.HasHead || len(session.Head.ValueCleanupPending) == 0 {
			return nil
		}
		head := session.Head
		return u.deps.Store.PublishSessionHead(loaded.sessionID, head, current.lock)
	}
	snapshot, err := u.deps.Store.ReadRecordSnapshot(loaded.sessionID, loaded.recordName)
	if err != nil {
		return err
	}
	if snapshot == nil || len(snapshot.Current.Head.ValueCleanupPending) == 0 {
		// Record 已不存在等于没有义务可清；这里不制造“Record 缺失”错误，no-op mutation 的目的只是
		// 完成清理，不是证明 Record 仍然存在（那由调用方的 loadContent 负责）。
		return nil
	}
	return u.deps.Store.PublishRecordHead(loaded.sessionID, loaded.recordName,
		snapshot.Current.Head, current.lock)
}

// readWarnings 返回只读命令的注解：未完全物化的组合需要显式恢复。
func readWarnings(loaded content) []protocol.Warning {
	if !loaded.hasPending() {
		return nil
	}
	return []protocol.Warning{recoveryRequiredWarning(loaded.recordName)}
}
