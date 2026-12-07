package definition

import (
	"context"

	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/storage/lock"
)

// ApplyRulesInput 是 `rules apply <json-file>` 的输入。
type ApplyRulesInput struct {
	// File 是 JSON 文件路径（必填位置参数）。
	File string
	// Merge 对应 `--merge`：保留输入未出现的既有 Rule。
	Merge bool
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// AddRuleInput 是 `rules add` 的输入。
type AddRuleInput struct {
	// Name 是 Rule name 原文。
	Name string
	// Rule 是完整 Whistle DSL block 原文。
	Rule string
	// Priority 是可选层内优先级；add 缺省 500，update 缺省保留。
	Priority *int
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// UpdateRuleInput 是 `rules update` 的输入。
type UpdateRuleInput struct {
	// Name 是 Rule name 原文。
	Name string
	// Rule 是完整 Whistle DSL block 原文。
	Rule string
	// Priority 是可选层内优先级；add 缺省 500，update 缺省保留。
	Priority *int
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// RemoveRuleInput 是 `rules remove` 的输入。
type RemoveRuleInput struct {
	// Name 是 Rule name 原文。
	Name string
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// ClearRulesInput 是 `rules clear` 的输入。
type ClearRulesInput struct {
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// ListRulesInput 是 `rules list` 的输入。
type ListRulesInput struct {
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// ResetRulesInput 是 `rules reset --record` 的输入。
//
// 它只接受 Record name：`rules reset` 没有 Session scope 语义（Session 规则没有“本轮起始”）。
type ResetRulesInput struct {
	// RecordName 是 Record name 原文。
	RecordName string
}

// ShowRuleInput 是 `rules show` 的输入。
type ShowRuleInput struct {
	// Name 是 Rule name 原文。
	Name string
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// rulesRequest 是 Rules mutation 的公共部分。
type rulesRequest struct {
	// operation 是 revision 记录的操作。
	operation store.RuleOperation
	// recordName 是已校验的 Record name；nil 表示 Session scope。
	recordName *string
	// applyMode 只在 apply 时给出。
	applyMode store.ApplyMode
	// transform 把当前内容变换成下一份 canonical RuleSet。
	transform func(current rules.Set) (rules.Mutation, error)
}

// resolveRecordName 校验 `--record` 原文。
//
// nil 表示没有提供（Session scope）；空串或非法 name 不是“没提供”，必须报 usage 错误而不是静默
// 退回 Session scope。
func resolveRecordName(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	if err := validateRecordName(*raw); err != nil {
		return nil, err
	}
	value := *raw
	return &value, nil
}

// ApplyRules 执行 `rules apply`。
//
// 输入文件在取锁前完整读取与解析：非法 JSON/超限不能先获取锁或产生任何 effect。
func (u *UseCase) ApplyRules(
	ctx context.Context,
	input ApplyRulesInput,
) (RulesMutationData, []protocol.Warning, error) {
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	limits := domainLimits()
	data, err := u.deps.Files.Read(input.File, limits.Rules.ApplyFileBytes)
	if err != nil {
		return RulesMutationData{}, nil, mapFileError(err, rules.CodeLimitExceeded, "applyFileBytes",
			limits.Rules.ApplyFileBytes)
	}
	parsed, err := rules.ParseApplyJSON(data, limits)
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	mode := rules.ApplyReplace
	storeMode := store.ApplyModeReplace
	if input.Merge {
		mode = rules.ApplyMerge
		storeMode = store.ApplyModeMerge
	}
	return u.mutateRules(ctx, rulesRequest{
		operation:  store.OperationApply,
		recordName: recordName,
		applyMode:  storeMode,
		transform: func(current rules.Set) (rules.Mutation, error) {
			if recordName == nil {
				return applySessionRules(current, parsed, mode, limits)
			}
			return rules.Apply(current, parsed, mode, limits)
		},
	})
}

// AddRule 执行 `rules add`。
func (u *UseCase) AddRule(
	ctx context.Context,
	input AddRuleInput,
) (RulesMutationData, []protocol.Warning, error) {
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	limits := domainLimits()
	if recordName == nil {
		if err := validateSessionRuleName(input.Name); err != nil {
			return RulesMutationData{}, nil, err
		}
	}
	return u.mutateRules(ctx, rulesRequest{
		operation:  store.OperationAdd,
		recordName: recordName,
		transform: func(current rules.Set) (rules.Mutation, error) {
			priority := rules.DefaultPriority
			if input.Priority != nil {
				priority = *input.Priority
			}
			return rules.AddWithPriority(current, rules.Rule{Name: input.Name, Value: input.Rule}, priority, limits)
		},
	})
}

// UpdateRule 执行 `rules update`。
func (u *UseCase) UpdateRule(
	ctx context.Context,
	input UpdateRuleInput,
) (RulesMutationData, []protocol.Warning, error) {
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	limits := domainLimits()
	return u.mutateRules(ctx, rulesRequest{
		operation:  store.OperationUpdate,
		recordName: recordName,
		transform: func(current rules.Set) (rules.Mutation, error) {
			return rules.UpdateWithPriority(current, rules.Rule{Name: input.Name, Value: input.Rule}, input.Priority, limits)
		},
	})
}

// RemoveRule 执行 `rules remove`。
func (u *UseCase) RemoveRule(
	ctx context.Context,
	input RemoveRuleInput,
) (RulesMutationData, []protocol.Warning, error) {
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	limits := domainLimits()
	return u.mutateRules(ctx, rulesRequest{
		operation:  store.OperationRemove,
		recordName: recordName,
		transform: func(current rules.Set) (rules.Mutation, error) {
			return rules.Remove(current, input.Name, limits)
		},
	})
}

// ClearRules 执行 `rules clear`。
func (u *UseCase) ClearRules(
	ctx context.Context,
	input ClearRulesInput,
) (RulesMutationData, []protocol.Warning, error) {
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	limits := domainLimits()
	return u.mutateRules(ctx, rulesRequest{
		operation:  store.OperationClear,
		recordName: recordName,
		transform: func(current rules.Set) (rules.Mutation, error) {
			if recordName == nil {
				return clearSessionRules(current, limits)
			}
			return rules.Clear(current, limits)
		},
	})
}

// mutateRules 是所有 Rules mutation 的公共流程。
//
// 顺序固定：lifecycle/Round 准入 → 读取当前 canonical 内容 → 计算候选（含输入校验）→ 校验候选的
// managed 正文与 3 MiB 上限 → running Session 先收敛 pending 并检查 drift → 发布 revision →
// running Session 物化并 read-back。任何一步失败都不会留下“HEAD 已推进但从未尝试物化”的状态，
// 唯一例外是 effect 本身失败（此时 pending 保留，下一次显式 mutation 收敛）。
func (u *UseCase) mutateRules(
	ctx context.Context,
	request rulesRequest,
) (RulesMutationData, []protocol.Warning, error) {
	recordName := ""
	if request.recordName != nil {
		recordName = *request.recordName
	}
	var data RulesMutationData
	warnings, err := u.withMutation(ctx, lock.OperationRulesMutate, func(ctx context.Context, current *mutation) error {
		if err := admitSession(current.state); err != nil {
			return err
		}
		if err := admitRulesScope(current.state, recordName); err != nil {
			return err
		}
		loaded, err := u.loadContent(current.state, recordName)
		if err != nil {
			return err
		}
		mutation, err := request.transform(loaded.rules)
		if err != nil {
			return err
		}
		if err := validateCandidate(recordName, mutation.Set, loaded.values); err != nil {
			return err
		}
		if err := u.reconcileRunning(ctx, current, recordName); err != nil {
			return err
		}
		revision := loaded.rulesRevision
		if mutation.Changed {
			result, err := u.appendRules(current, recordName, mutation.Set, store.RevisionMeta{
				Operation:   request.operation,
				OperationID: current.operationID,
				CreatedAt:   u.now(),
				ApplyMode:   request.applyMode,
			})
			if err != nil {
				return err
			}
			revision = result.Revision.RulesRevision
			if result.Changed {
				if err := u.materializeRunning(ctx, current, recordName); err != nil {
					return err
				}
			}
		} else if err := u.finishCleanupObligation(current, loaded); err != nil {
			return err
		}
		data = RulesMutationData{
			Operation:  string(request.operation),
			Scope:      scopeName(recordName),
			RecordName: recordName,
			Changed:    mutation.Changed,
			Revision:   revision,
			RuleCount:  len(mutation.Set.Rules),
			Changes: RuleChanges{
				Added:   mutation.Changes.Added,
				Updated: mutation.Changes.Updated,
				Removed: mutation.Changes.Removed,
			},
		}
		return nil
	})
	if err != nil {
		return RulesMutationData{}, nil, err
	}
	return data, warnings, nil
}

// ListRules 执行 `rules list`。
//
// 只读命令不获取 mutation 锁，也不 reconcile：它读取一次 atomic HEAD 及其引用的不可变内容，允许
// 返回完整但略旧的快照，但绝不返回撕裂的 item。
func (u *UseCase) ListRules(ctx context.Context, input ListRulesInput) ([]RuleItem, []protocol.Warning, error) {
	_ = ctx
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return nil, nil, err
	}
	name := ""
	if recordName != nil {
		name = *recordName
	}
	state, err := u.readTarget()
	if err != nil {
		return nil, nil, err
	}
	if err := admitSession(state); err != nil {
		return nil, nil, err
	}
	loaded, err := u.loadContent(state, name)
	if err != nil {
		return nil, nil, err
	}
	items := make([]RuleItem, 0, len(loaded.rules.Rules))
	for _, rule := range rules.EffectiveRules(loaded.rules, ruleLayer(name)) {
		items = append(items, RuleItem{
			Scope:      scopeName(name),
			RecordName: name,
			Revision:   loaded.rulesRevision,
			Name:       rule.Name,
			Value:      rule.Value,
			Priority:   rule.Priority,
			Layer:      rule.Layer(ruleLayer(name)),
			Profile:    rule.Origin.Selector(),
		})
	}
	return items, readWarnings(loaded), nil
}

// ShowRule 执行 `rules show`。
func (u *UseCase) ShowRule(ctx context.Context, input ShowRuleInput) (RuleItem, []protocol.Warning, error) {
	_ = ctx
	// name 是 usage 输入，先于目标解析校验：非法 name 不应该因为 Record 恰好缺失而变成 operational 错误。
	normalized, err := rules.NormalizeName(input.Name)
	if err != nil {
		return RuleItem{}, nil, err
	}
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return RuleItem{}, nil, err
	}
	name := ""
	if recordName != nil {
		name = *recordName
	}
	state, err := u.readTarget()
	if err != nil {
		return RuleItem{}, nil, err
	}
	if err := admitSession(state); err != nil {
		return RuleItem{}, nil, err
	}
	loaded, err := u.loadContent(state, name)
	if err != nil {
		return RuleItem{}, nil, err
	}
	for _, rule := range rules.EffectiveRules(loaded.rules, ruleLayer(name)) {
		if rule.Name == normalized {
			return RuleItem{
				Scope:      scopeName(name),
				RecordName: name,
				Revision:   loaded.rulesRevision,
				Name:       rule.Name,
				Value:      rule.Value,
				Priority:   rule.Priority,
				Layer:      rule.Layer(ruleLayer(name)),
				Profile:    rule.Origin.Selector(),
			}, readWarnings(loaded), nil
		}
	}
	return RuleItem{}, nil, ruleNotFoundError(normalized)
}

// RebuildRules 执行 `rules rebuild`。
//
// 它是 running Session 唯一的显式修复入口：只校验并重写 drifted 的 managed artifact，不改变任何
// canonical revision；active Round 期间拒绝（SESSION_BUSY），由 Round 包在收敛后重试。
func (u *UseCase) RebuildRules(
	ctx context.Context,
) (RulesRebuildData, []protocol.Warning, error) {
	var data RulesRebuildData
	warnings, err := u.withMutation(ctx, lock.OperationRulesRebuild, func(ctx context.Context, current *mutation) error {
		if err := admitRebuild(current.state); err != nil {
			return err
		}
		if err := u.deps.Runtime.EnsureHealthy(ctx, current.sessionID); err != nil {
			return err
		}
		port, err := runningPort(current.state)
		if err != nil {
			return err
		}
		result, err := u.deps.Materializer.Rebuild(ctx, current.materializeInput(port))
		if err != nil {
			return err
		}
		data = RulesRebuildData{
			Operation:     "rebuild",
			Changed:       result.Changed,
			CheckedCount:  result.CheckedCount,
			RepairedCount: result.RepairedCount,
			Verified:      true,
		}
		return nil
	})
	if err != nil {
		return RulesRebuildData{}, nil, err
	}
	return data, warnings, nil
}

// ruleLayer 将已解析 scope 投影为排序与公开输出共用的层标识。
func ruleLayer(recordName string) rules.Layer {
	if recordName != "" {
		return rules.LayerRecord
	}
	return rules.LayerSession
}
