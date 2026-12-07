package materialize

import (
	"context"

	"w2x/internal/config/managed"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/whistle/control"
)

// 本文件实现 Round 生命周期需要的 Record active list 物化。
//
// 职责边界：
//   - 只有本文件写 `w2x-record-active-managed`；
//   - 每次写入都要求 Record Rule HEAD 已经 durable 地指向本轮（`activeRound.roundId`），read-back
//     通过后才把 `activeRound.materialized` 推进到 desired；
//   - R21 局部优先：Record list 必须排在 Session list 之前，读回时校验顺序，`backRulesFirst` 直接
//     报 capability drift；
//   - 它不创建 Round 身份、不写 round.json、不判断 phase 迁移；那些属于 Round 用例层。
//
// 它也不持有 Session 锁的获取权：调用方必须已经持有该 Session 的 mutation 锁，每次 Whistle effect
// 之前会再复核一次。

// RecordInput 是一次 Record active list 物化的作用对象。
type RecordInput struct {
	// Input 提供 SessionID/Port/OperationID/Lock。
	Input
	// RecordName 是目标 Record。
	RecordName string
}

// RecordStartRevisions 是 `record start` 确认的起始 revision 组合。
//
// SessionRevision 是 Session Rule HEAD 的 desired rules revision（旧 Session 没有 HEAD 时为 0）；
// RecordRevision/RecordValuesRevision 是 Record 当前 desired 组合。它们进入 round.json，供
// `rules reset --record` 精确恢复。
type RecordStartRevisions struct {
	// SessionRevision 是 Session Rules revision。
	SessionRevision int
	// RecordRevision 是 Record Rules revision。
	RecordRevision int
	// RecordValuesRevision 是 Record Value 快照 revision。
	RecordValuesRevision int
}

// PrepareRecordStart 在创建 Round 之前做只读物化预检。
//
// 它证明三件事：Session list 恰好是 canonical desired 且 selected；Record active list 为空且未选中；
// 优先级顺序符合 R21。任一不符返回 MANAGED_RULES_DIRTY（唯一覆盖入口是 `rules rebuild`），因此在
// 生成 roundId、保留 sequence 或写任何本地状态之前就失败。
func (m *Materializer) PrepareRecordStart(ctx context.Context, input RecordInput) (RecordStartRevisions, error) {
	return m.prepareRecordStart(ctx, input, "")
}

// ResumeRecordStart 是 `record start` resume 分支的只读预检。
//
// 仅在 Session 指针已是 registering 时调用：指针是 start 的本地 commit point，它一旦发布，Record
// Rule HEAD 的 fence 只可能是三种现场之一：
//   - 还没发布（崩溃在指针与 HEAD 之间）：HEAD 仍 idle，按首次 start 的规则重做；
//   - 已 fence 到本轮（BeginRecordRound 的第一件事）；
//   - 已 fence 到别的 Round：两个权威源不一致，按 RECORD_ACTIVE_ROUND 拒绝。
//
// Record active list 只接受两种可证明的现场：仍为空/未选中（Whistle 写入未生效），或正文已经等于
// desired（写入生效，selected 位或顺序可能还没补上）。其他正文只能是外部改写，照旧报
// MANAGED_RULES_DIRTY 并要求 `rules rebuild`。首次 start 的预检没有因此放宽。
func (m *Materializer) ResumeRecordStart(
	ctx context.Context,
	input RecordInput,
	resumeRoundID string,
) (RecordStartRevisions, error) {
	if resumeRoundID == "" {
		// 空 roundId 会让 fence 校验退化成首次 start 的语义，调用方必须显式给出要恢复的那一轮。
		return RecordStartRevisions{}, canonicalInvalid(input.SessionID, input.RecordName,
			"RESUME_ROUND_ID_REQUIRED")
	}
	return m.prepareRecordStart(ctx, input, resumeRoundID)
}

// prepareRecordStart 是首次 start 与 resume 共用的只读预检。
//
// resumeRoundID 为空表示首次 start：任何已存在的 Record fence 都拒绝。非空表示 resume：接受“fence
// 正是这一轮”以及“fence 还没发布”，并对 Record active list 放宽到“已写入期望正文”。
func (m *Materializer) prepareRecordStart(
	ctx context.Context,
	input RecordInput,
	resumeRoundID string,
) (RecordStartRevisions, error) {
	session, err := m.deps.Store.ReadSessionCurrent(input.SessionID)
	if err != nil {
		return RecordStartRevisions{}, err
	}
	record, err := m.requireRecord(input)
	if err != nil {
		return RecordStartRevisions{}, err
	}
	if record.Head.ActiveRound != nil && (resumeRoundID == "" ||
		record.Head.ActiveRound.RoundID != resumeRoundID) {
		return RecordStartRevisions{}, canonicalInvalid(input.SessionID, input.RecordName, "RECORD_ACTIVE_ROUND")
	}
	lists, err := m.read(ctx, input.Input)
	if err != nil {
		return RecordStartRevisions{}, err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return RecordStartRevisions{}, err
	}
	if session.HasHead {
		expected, renderErr := managed.RenderSessionBody(session.Desired.Rules, session.Desired.Values)
		if renderErr != nil {
			return RecordStartRevisions{}, renderErr
		}
		if !matchesSession(lists, expected) {
			return RecordStartRevisions{}, dirtyError(input.SessionID, artifactSessionList)
		}
	} else if !matchesSession(lists, control.HTTPSInterceptBaseline) {
		// 旧 Session 没有 Rule HEAD：Session list 必须仍是 HTTPS 基线，否则外部改写过它。
		return RecordStartRevisions{}, dirtyError(input.SessionID, artifactSessionList)
	}
	if resumeRoundID == "" {
		if !matchesIdleRecord(lists) {
			return RecordStartRevisions{}, dirtyError(input.SessionID, artifactRecordList)
		}
		if err := verifyOrderAsDirty(lists, input.SessionID); err != nil {
			return RecordStartRevisions{}, err
		}
	} else {
		expected, renderErr := managed.RenderRecordBody(record.Desired.Rules, record.Desired.Values,
			input.RecordName)
		if renderErr != nil {
			return RecordStartRevisions{}, renderErr
		}
		// 这里刻意不做顺序校验：resume 的 BeginRecordRound 会重写/补 selected 位并用 MoveBefore 修正
		// R21 顺序；顺序不符是本次 effect 的中间状态，不是需要 rebuild 的 drift。
		if !matchesIdleRecord(lists) && !matchesRecordBody(lists, expected) {
			return RecordStartRevisions{}, dirtyError(input.SessionID, artifactRecordList)
		}
	}
	return RecordStartRevisions{
		SessionRevision:      session.Desired.RulesRevision,
		RecordRevision:       record.Head.Desired.RulesRevision,
		RecordValuesRevision: record.Head.Desired.ValuesRevision,
	}, nil
}

// BeginRecordRound 物化 Record active list 并确认 Round 的规则已生效。
//
// 顺序固定：先把 Record Rule HEAD 从 idle 推进为 `{roundId, materialized:null}`（明确的 pending
// fence），再写 Whistle 并 read-back，最后才把 materialized 推进到 desired。中途崩溃时 HEAD 仍指向
// 本轮且 materialized 为旧值/null，重试会覆盖同一 desired；不会出现“列表生效但 HEAD 不承认”的窗口。
func (m *Materializer) BeginRecordRound(ctx context.Context, input RecordInput, roundID string) error {
	record, err := m.requireRecord(input)
	if err != nil {
		return err
	}
	if record.Head.ActiveRound != nil && record.Head.ActiveRound.RoundID != roundID {
		return canonicalInvalid(input.SessionID, input.RecordName, "RECORD_ACTIVE_ROUND")
	}
	if record.Head.ActiveRound == nil {
		head := record.Head
		head.ActiveRound = &store.RecordActiveRound{RoundID: roundID}
		if err := m.deps.Store.PublishRecordHead(input.SessionID, input.RecordName, head, input.Lock); err != nil {
			return err
		}
	}
	return m.materializeRecord(ctx, input)
}

// ReconcileRecordMutation 是 active Record 普通 Rules/Values mutation 的前置收敛。
//
// 与 Session scope 的 `ReconcileRunningMutation` 同构：`materialized != desired` 时按 canonical desired
// 幂等覆盖；没有 pending 时正文必须逐字节等于 render(desired)，否则返回 MANAGED_RULES_DIRTY 且不写
// Whistle——唯一覆盖入口是显式 `rules rebuild`。
func (m *Materializer) ReconcileRecordMutation(ctx context.Context, input RecordInput) error {
	record, err := m.requireRecord(input)
	if err != nil {
		return err
	}
	if record.Head.ActiveRound == nil {
		return canonicalInvalid(input.SessionID, input.RecordName, "RECORD_ACTIVE_ROUND_MISSING")
	}
	lists, err := m.read(ctx, input.Input)
	if err != nil {
		return err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return err
	}
	expected, err := managed.RenderRecordBody(record.Desired.Rules, record.Desired.Values, input.RecordName)
	if err != nil {
		return err
	}
	state := lists.List(control.ManagedRecordActiveListName)
	if state.Present && state.Selected && state.Value == expected {
		if record.Head.ActiveRound.Materialized != nil &&
			record.Head.ActiveRound.Materialized.Equal(record.Head.Desired) {
			return verifyOrderAsDirty(lists, input.SessionID)
		}
		// 正文已经等于 desired，只推进 materialized，不重复写 Whistle。
		return m.advanceRecordMaterialized(input, record.Head)
	}
	if record.Head.ActiveRound.Materialized != nil &&
		!record.Head.ActiveRound.Materialized.Equal(record.Head.Desired) {
		// 已知 pending：覆盖是授权行为，不属于 drift。
		return m.writeRecordActive(ctx, input, expected)
	}
	if record.Head.ActiveRound.Materialized == nil {
		// materialized 为 null 也是 pending：本轮还没有验证过任何组合。
		return m.writeRecordActive(ctx, input, expected)
	}
	return dirtyError(input.SessionID, artifactRecordList)
}

// MaterializeRecordDesired 把已经 durable 的 Record desired 写入 active list 并推进 materialized。
//
// 调用方必须已经在本地 commit 了新 revision。没有 pending 时它只复核正文（防止把并发 drift 当成
// 成功），不再重写 Whistle。
func (m *Materializer) MaterializeRecordDesired(ctx context.Context, input RecordInput) error {
	record, err := m.requireRecord(input)
	if err != nil {
		return err
	}
	if record.Head.ActiveRound == nil {
		return canonicalInvalid(input.SessionID, input.RecordName, "RECORD_ACTIVE_ROUND_MISSING")
	}
	lists, err := m.read(ctx, input.Input)
	if err != nil {
		return err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return err
	}
	expected, err := managed.RenderRecordBody(record.Desired.Rules, record.Desired.Values, input.RecordName)
	if err != nil {
		return err
	}
	materialized := record.Head.ActiveRound.Materialized
	if materialized != nil && materialized.Equal(record.Head.Desired) {
		state := lists.List(control.ManagedRecordActiveListName)
		if !state.Present || !state.Selected || state.Value != expected {
			return effectUnknown(input.SessionID, "READ_BACK_UNVERIFIED")
		}
		return verifyOrder(lists, input.SessionID)
	}
	return m.writeRecordActive(ctx, input, expected)
}

// ClearRecordActive 撤掉 Record active list 并清空 Record Rule HEAD 的 activeRound。
//
// 它是 stop/abort 的唯一副作用路径：先写空正文并 unselect，read-back 通过后才把 HEAD 变回 idle。
// 中途崩溃只留下“列表已空、HEAD 仍指向本轮”的可重试状态；重复执行幂等。
func (m *Materializer) ClearRecordActive(ctx context.Context, input RecordInput) error {
	if err := m.assertOwned(input.Input); err != nil {
		return err
	}
	lists, err := m.deps.Lists.Write(ctx, input.Port, control.ManagedRecordActiveListName, "", false)
	if err != nil {
		return effectUnknown(input.SessionID, effectReason(err))
	}
	if !matchesIdleRecord(lists) {
		return effectUnknown(input.SessionID, "RECORD_LIST_NOT_CLEARED")
	}
	if err := verifyOrder(lists, input.SessionID); err != nil {
		return err
	}
	return m.clearRecordHead(input)
}

// DeferRecordActiveCleanup 记录“下一次 session start 清理 Record list”的义务。
//
// 它只在 Whistle 已被证明消失、无法当场 read-back 时使用：先写 Session Rule HEAD 的
// `recordCleanupPending`（durable 义务），再清空 Record Rule HEAD 的 activeRound。顺序不能反：反过来
// 一旦崩溃，Record 已 idle 但没人知道运行时列表还没撤掉，临时规则会继续影响新请求。
func (m *Materializer) DeferRecordActiveCleanup(ctx context.Context, input RecordInput) error {
	_ = ctx
	if err := m.assertOwned(input.Input); err != nil {
		return err
	}
	session, err := m.deps.Store.ReadSessionCurrent(input.SessionID)
	if err != nil {
		return err
	}
	if !session.HasHead {
		return canonicalStateMissing(input.SessionID)
	}
	head := session.Head
	if !head.RecordCleanupPending {
		head.RecordCleanupPending = true
		if err := m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock); err != nil {
			return err
		}
	}
	return m.clearRecordHead(input)
}

// materializeRecord 写入 Record active 正文并推进 materialized。
func (m *Materializer) materializeRecord(ctx context.Context, input RecordInput) error {
	record, err := m.requireRecord(input)
	if err != nil {
		return err
	}
	expected, err := managed.RenderRecordBody(record.Desired.Rules, record.Desired.Values, input.RecordName)
	if err != nil {
		return err
	}
	lists, err := m.read(ctx, input.Input)
	if err != nil {
		return err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return err
	}
	state := lists.List(control.ManagedRecordActiveListName)
	materialized := record.Head.ActiveRound.Materialized
	if materialized != nil && materialized.Equal(record.Head.Desired) &&
		state.Present && state.Selected && state.Value == expected {
		return verifyOrder(lists, input.SessionID)
	}
	return m.writeRecordActive(ctx, input, expected)
}

// writeRecordActive 写入 Record active 正文、selected 位与顺序，并 read-back 验证。
func (m *Materializer) writeRecordActive(ctx context.Context, input RecordInput, expected string) error {
	if err := m.assertOwned(input.Input); err != nil {
		return err
	}
	lists, err := m.deps.Lists.Write(ctx, input.Port, control.ManagedRecordActiveListName, expected, true)
	if err != nil {
		return effectUnknown(input.SessionID, effectReason(err))
	}
	state := lists.List(control.ManagedRecordActiveListName)
	if !state.Present || !state.Selected || state.Value != expected {
		return effectUnknown(input.SessionID, "READ_BACK_UNVERIFIED")
	}
	// R21 要求两份 list 同时 selected：Record list 生效的前提是 Session 基线也仍然生效。只看 Record
	// list 会把“Session list 已取消选中或被改写”的现场记成已验证效果，materialized 随后被推进到
	// desired，就没人再发现这个 drift 了。
	//
	// 分类按现有口径：Record list 不符可能是本次写入没生效，因此是 RULE_EFFECT_UNKNOWN（可重试）；
	// 而 Session list 不是本次 effect 写的，它不符只能是外部改写，与 start 预检同一分类
	// MANAGED_RULES_DIRTY，唯一覆盖入口仍是 `rules rebuild`。
	sessionExpected, err := m.expectedSessionBody(input.SessionID)
	if err != nil {
		return err
	}
	if !matchesSession(lists, sessionExpected) {
		return dirtyError(input.SessionID, artifactSessionList)
	}
	if orderNeedsRecordFirst(lists) {
		lists, err = m.deps.Lists.MoveBefore(ctx, input.Port,
			control.ManagedRecordActiveListName, control.ManagedSessionListName)
		if err != nil {
			return effectUnknown(input.SessionID, effectReason(err))
		}
		state = lists.List(control.ManagedRecordActiveListName)
		if orderNeedsRecordFirst(lists) || !state.Present || !state.Selected || state.Value != expected {
			return effectUnknown(input.SessionID, "MANAGED_LIST_ORDER_UNVERIFIED")
		}
		// MoveBefore 之后重新确认 Session list：两次 effect 之间它可能被外部改写。
		if !matchesSession(lists, sessionExpected) {
			return dirtyError(input.SessionID, artifactSessionList)
		}
	}
	if err := verifyOrder(lists, input.SessionID); err != nil {
		return err
	}
	record, err := m.requireRecord(input)
	if err != nil {
		return err
	}
	return m.advanceRecordMaterialized(input, record.Head)
}

// advanceRecordMaterialized 把 activeRound.materialized 推进到 desired。
func (m *Materializer) advanceRecordMaterialized(input RecordInput, head store.RecordHead) error {
	if head.ActiveRound == nil {
		return canonicalInvalid(input.SessionID, input.RecordName, "RECORD_ACTIVE_ROUND_MISSING")
	}
	if head.ActiveRound.Materialized != nil && head.ActiveRound.Materialized.Equal(head.Desired) {
		return nil
	}
	materialized := head.Desired
	head.ActiveRound.Materialized = &materialized
	return m.deps.Store.PublishRecordHead(input.SessionID, input.RecordName, head, input.Lock)
}

// clearRecordHead 把 Record Rule HEAD 恢复为 idle（activeRound: null）。
func (m *Materializer) clearRecordHead(input RecordInput) error {
	record, err := m.requireRecord(input)
	if err != nil {
		return err
	}
	if record.Head.ActiveRound == nil {
		return nil
	}
	head := record.Head
	head.ActiveRound = nil
	return m.deps.Store.PublishRecordHead(input.SessionID, input.RecordName, head, input.Lock)
}

// requireRecord 读取必须存在的 Record HEAD。
func (m *Materializer) requireRecord(input RecordInput) (*store.RecordCurrent, error) {
	record, err := m.deps.Store.ReadRecordCurrent(input.SessionID, input.RecordName)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, protocol.NewError(protocol.CategoryOperational, store.CodeRecordNotFound,
			"Record was not found", protocol.Object{"recordName": input.RecordName})
	}
	return record, nil
}

// canonicalInvalid 构造 Record canonical 状态错误。
func canonicalInvalid(sessionID, recordName, reason string) error {
	return protocol.NewError(protocol.CategoryOperational, store.CodeCanonicalStateInvalid,
		"Canonical Record Rules state is invalid or unavailable", protocol.Object{
			"sessionId": sessionID, "recordName": recordName, "reasonCode": reason,
		})
}

// matchesRecordBody 判断 Record active list 是否已经带着期望正文。
//
// resume 时 selected 位可能还没设置（Whistle 的写入分成 rules/add 与 selection 两步），因此这里只看
// 正文；BeginRecordRound 会补齐 selected 位并 read-back。
func matchesRecordBody(lists control.ManagedLists, expected string) bool {
	state := lists.List(control.ManagedRecordActiveListName)
	return state.Present && state.Value == expected
}

// expectedSessionBody 返回 Session managed list 的期望正文。
//
// 检查点 1 的旧 Session 没有 Rule HEAD，期望正文固定是 HTTPS intercept 基线（ADR 0017 工程默认）；
// 其余情况按 canonical desired 渲染。
func (m *Materializer) expectedSessionBody(sessionID string) (string, error) {
	current, err := m.deps.Store.ReadSessionCurrent(sessionID)
	if err != nil {
		return "", err
	}
	if !current.HasHead {
		return control.HTTPSInterceptBaseline, nil
	}
	return managed.RenderSessionBody(current.Desired.Rules, current.Desired.Values)
}
