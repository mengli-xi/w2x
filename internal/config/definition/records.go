package definition

import (
	"context"

	"w2x/internal/config/name"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage/lock"
)

// sessionState 是 Session durable state 的别名，让 records.go 的签名不必重复导入长路径。
type sessionState = session.State

// CreateRecordInput 是 `record create` 的输入。
type CreateRecordInput struct {
	// Name 是 Record name 原文。
	Name string
}

// RemoveRecordInput 是 `record remove` 的输入。
type RemoveRecordInput struct {
	// Name 是 Record name 原文。
	Name string
	// Force 表示允许级联删除 Round 历史。
	Force bool
}

// RecordStatusInput 是 `record status` 的输入。
type RecordStatusInput struct {
	// Name 是 Record name 原文。
	Name string
}

// validateRecordName 校验 Record name 文法。
//
// 它只做文法和保留形状校验（UUID v4 形状被拒绝），不做 trim/大小写折叠：name 同时是持久化路径。
func validateRecordName(value string) error {
	if !name.ValidRecordName(value) {
		return recordNameInvalidError()
	}
	return nil
}

// CreateRecord 执行 `record create`。
//
// 定义必须显式创建，不因 rules/values/start 隐式出现。数量上限在创建目录之前判断，超限不产生任何
// 副作用，也不自动淘汰旧 Record。
func (u *UseCase) CreateRecord(
	ctx context.Context,
	input CreateRecordInput,
) (RecordCreateData, []protocol.Warning, error) {
	if err := validateRecordName(input.Name); err != nil {
		return RecordCreateData{}, nil, err
	}
	var data RecordCreateData
	warnings, err := u.withMutation(ctx, lock.OperationRecordMutate, func(ctx context.Context, current *mutation) error {
		if err := admitSession(current.state); err != nil {
			return err
		}
		names, err := u.deps.Store.ListRecordNames(current.sessionID)
		if err != nil {
			return err
		}
		if len(names) >= u.deps.Limits.RecordsPerSession {
			return recordLimitError(u.deps.Limits.RecordsPerSession)
		}
		definition, err := u.deps.Store.CreateRecordDefinition(
			current.sessionID, input.Name, current.operationID, u.now(), current.lock)
		if err != nil {
			return err
		}
		data = RecordCreateData{Changed: true, Record: projectRecord(*definition, 0, nil)}
		return nil
	})
	if err != nil {
		return RecordCreateData{}, nil, err
	}
	return data, warnings, nil
}

// RemoveRecord 执行 `record remove`。
//
// 只允许 idle Record；有 Round 历史时必须显式 `--force`，`--force` 也不能绕过 active 保护。删除以
// quarantine rename 为 commit point，name 立即可以复用；Whistle cache 不参与本事务。
func (u *UseCase) RemoveRecord(
	ctx context.Context,
	input RemoveRecordInput,
) (RecordRemoveData, []protocol.Warning, error) {
	if err := validateRecordName(input.Name); err != nil {
		return RecordRemoveData{}, nil, err
	}
	var data RecordRemoveData
	warnings, err := u.withMutation(ctx, lock.OperationRecordMutate, func(ctx context.Context, current *mutation) error {
		if err := admitSession(current.state); err != nil {
			return err
		}
		if err := admitActiveRecord(current.state, input.Name); err != nil {
			return err
		}
		loaded, err := u.loadContent(current.state, input.Name)
		if err != nil {
			return err
		}
		definition := loaded.recordDefinition
		if definition == nil {
			return recordNotFoundError(input.Name)
		}
		if definition.RoundCount > 0 && !input.Force {
			return recordHasRoundsError(input.Name, definition.RoundCount)
		}
		summary := projectRecord(*definition, loaded.rulesRevision, activeRoundID(current.state, input.Name))
		removal, err := u.deps.Store.RemoveRecordDefinition(current.sessionID, input.Name, current.lock)
		if err != nil {
			return err
		}
		if removal.Removed && !removal.QuarantineCleanupComplete {
			current.addWarning(quarantineCleanupWarning(input.Name))
		}
		data = RecordRemoveData{Changed: true, Record: summary, DeletedRounds: definition.RoundCount}
		return nil
	})
	if err != nil {
		return RecordRemoveData{}, nil, err
	}
	return data, warnings, nil
}

// ListRecords 执行 `record list`。
//
// 只读枚举按 name 升序；每一项的 definition 与 Rule HEAD 都来自同一个稳定读取窗口，读取期间
// Record 目录被替换时整条命令返回 RECORD_CHANGED，而不是跳过或返回半新半旧的 item。
func (u *UseCase) ListRecords(ctx context.Context) ([]RecordListItem, []protocol.Warning, error) {
	_ = ctx
	state, err := u.readTarget()
	if err != nil {
		return nil, nil, err
	}
	if err := admitSession(state); err != nil {
		return nil, nil, err
	}
	sessionID := state.Identity().ID
	names, err := u.deps.Store.ListRecordNames(sessionID)
	if err != nil {
		return nil, nil, err
	}
	items := make([]RecordListItem, 0, len(names))
	for _, recordName := range names {
		summary, err := u.readRecordSummary(state, recordName)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, RecordListItem{ItemType: "record", Record: summary})
	}
	return items, nil, nil
}

// StatusRecord 执行 `record status`。
//
// `activeRound` 来自 Session 指针 + 该轮账本；`lastRound` 来自 Record 定义记录的最后一个终态账本。
// 账本缺失或指针与 HEAD 指向不同一轮时 fail closed（ROUND_STATE_INVALID / canonical 状态错误），不把
// 未知历史伪装成 null。
func (u *UseCase) StatusRecord(
	ctx context.Context,
	input RecordStatusInput,
) (RecordStatusData, []protocol.Warning, error) {
	_ = ctx
	if err := validateRecordName(input.Name); err != nil {
		return RecordStatusData{}, nil, err
	}
	state, err := u.readTarget()
	if err != nil {
		return RecordStatusData{}, nil, err
	}
	if err := admitSession(state); err != nil {
		return RecordStatusData{}, nil, err
	}
	snapshot, err := u.deps.Store.ReadRecordSnapshot(state.Identity().ID, input.Name)
	if err != nil {
		return RecordStatusData{}, nil, err
	}
	if snapshot == nil {
		return RecordStatusData{}, nil, recordNotFoundError(input.Name)
	}
	if err := validateRecordRoundAlignment(state, snapshot); err != nil {
		return RecordStatusData{}, nil, err
	}
	summary := projectRecord(snapshot.Definition, snapshot.Current.Head.Desired.RulesRevision,
		activeRoundID(state, input.Name))
	active, last, err := u.recordRoundViews(state, input.Name, snapshot.Definition)
	if err != nil {
		return RecordStatusData{}, nil, err
	}
	return RecordStatusData{Record: summary, ActiveRound: active, LastRound: last}, nil, nil
}

// recordRoundViews 投影一个 Record 的 active/last Round。
//
// active 依赖 Session 指针：账本 status 是“最后确认的阶段”，指针 phase 才是“现在处于什么阶段”。
// 账本已经进入终态而指针尚未清除时，只把它投影成 lastRound：终态 Round 不再是 active。
func (u *UseCase) recordRoundViews(
	state sessionState,
	recordName string,
	definition store.RecordDefinition,
) (*RoundSummary, *RoundSummary, error) {
	sessionID := state.Identity().ID
	var active *RoundSummary
	pointer := activeRoundForRecord(state, recordName)
	if pointer != nil {
		ledger, err := u.deps.Store.ReadRound(sessionID, recordName, pointer.RoundID)
		if err != nil {
			return nil, nil, err
		}
		if ledger == nil {
			return nil, nil, roundStateInvalidError(recordName, pointer.RoundID,
				string(pointer.Phase), "ACTIVE_ROUND_LEDGER_MISSING")
		}
		if !ledger.Status.Terminal() {
			phase := pointer.Phase
			summary := projectRound(*ledger, &phase)
			active = &summary
		}
	}
	last, err := u.lastRoundSummary(sessionID, recordName, definition, active)
	if err != nil {
		return nil, nil, err
	}
	return active, last, nil
}

// lastRoundSummary 返回最近一个终态 Round。
//
// 定义里的 lastRoundId 是正常路径；它缺失但账本已有终态时（终态已写、计数器尚未推进的崩溃窗口）
// 以账本为准取序号最大的终态，避免把已经发生的 Round 报成不存在。
func (u *UseCase) lastRoundSummary(
	sessionID, recordName string,
	definition store.RecordDefinition,
	active *RoundSummary,
) (*RoundSummary, error) {
	if definition.LastRoundID != nil {
		ledger, err := u.deps.Store.ReadRound(sessionID, recordName, *definition.LastRoundID)
		if err != nil {
			return nil, err
		}
		if ledger == nil {
			return nil, roundStateInvalidError(recordName, *definition.LastRoundID, "",
				"ROUND_LEDGER_UNAVAILABLE")
		}
		summary := projectRound(*ledger, nil)
		return &summary, nil
	}
	ledgers, err := u.deps.Store.ListRounds(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	for _, ledger := range ledgers {
		if !ledger.Status.Terminal() {
			continue
		}
		if active != nil && active.ID == ledger.ID {
			continue
		}
		summary := projectRound(ledger, nil)
		return &summary, nil
	}
	return nil, nil
}

// readRecordSummary 读取一条 Record 的定义投影。
func (u *UseCase) readRecordSummary(state sessionState, recordName string) (RecordSummary, error) {
	snapshot, err := u.deps.Store.ReadRecordSnapshot(state.Identity().ID, recordName)
	if err != nil {
		return RecordSummary{}, err
	}
	if snapshot == nil {
		return RecordSummary{}, recordNotFoundError(recordName)
	}
	if err := validateRecordRoundAlignment(state, snapshot); err != nil {
		return RecordSummary{}, err
	}
	return projectRecord(snapshot.Definition, snapshot.Current.Head.Desired.RulesRevision,
		activeRoundID(state, recordName)), nil
}

// projectRecord 把定义投影成公开 summary。
func projectRecord(definition store.RecordDefinition, rulesRevision int, active *string) RecordSummary {
	return RecordSummary{
		SessionID:            definition.SessionID,
		Name:                 definition.Name,
		CreatedAt:            definition.CreatedAt,
		UpdatedAt:            definition.UpdatedAt,
		Revision:             definition.Revision,
		CurrentRulesRevision: rulesRevision,
		RoundCount:           definition.RoundCount,
		ActiveRoundID:        active,
		LastRoundID:          definition.LastRoundID,
	}
}

// admitActiveRecord 判断目标 Record 是否有 active Round。
//
// 只有目标 Record 自己的 open Round 阻止删除；其他 Record 的 active Round 与这次删除无关（R24 的
// 作用域隔离）。
func admitActiveRecord(state sessionState, recordName string) error {
	if activeRoundForRecord(state, recordName) == nil {
		return nil
	}
	return recordActiveError(recordName)
}

// activeRoundID 返回该 Record 的 active Round ID；没有 open Round 时为 nil。
func activeRoundID(state sessionState, recordName string) *string {
	round := activeRoundForRecord(state, recordName)
	if round == nil {
		return nil
	}
	roundID := round.RoundID
	return &roundID
}
