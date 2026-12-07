package definition

import (
	"context"

	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/storage/lock"
)

// ValueInput 是 `values add/update` 的正文来源。
//
// 两个字段恰好一个非 nil：positional `<value>` 与 `--file <path>` 二选一。两者都给或都不给都在
// 任何持久化/Whistle effect 之前失败。
type ValueInput struct {
	// Value 是 positional 正文；nil 表示没有提供。
	Value *string
	// File 是 `--file` 路径；nil 表示没有提供。
	File *string
}

// AddValueInput 是 `values add` 的输入。
type AddValueInput struct {
	// Name 是 logical name 原文。
	Name string
	// Content 是正文来源。
	Content ValueInput
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// UpdateValueInput 是 `values update` 的输入。
type UpdateValueInput struct {
	// Name 是 logical name 原文。
	Name string
	// Content 是正文来源。
	Content ValueInput
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// RemoveValueInput 是 `values remove` 的输入。
type RemoveValueInput struct {
	// Name 是 logical name 原文。
	Name string
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// ListValuesInput 是 `values list` 的输入。
type ListValuesInput struct {
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// ShowValueInput 是 `values show` 的输入。
type ShowValueInput struct {
	// Name 是 logical name 原文。
	Name string
	// RecordName 是 `--record` 的原始值；nil 表示 Session scope。
	RecordName *string
}

// valuesRequest 是 Values mutation 的公共部分。
type valuesRequest struct {
	// operation 是 add/update/remove。
	operation string
	// name 是已规范化的 logical name。
	name string
	// recordName 是已校验的 Record name；nil 表示 Session scope。
	recordName *string
	// transform 把当前 ValueSet 变换成下一份 canonical 内容。
	transform func(current values.Set, updatedAt string) (values.Mutation, error)
}

// readValueContent 解析 `values add/update` 的正文来源。
//
// 文件复制的是内容：canonical item 不保存源路径，也不按扩展名解释 JSON。
func (u *UseCase) readValueContent(input ValueInput) (string, error) {
	if (input.Value == nil) == (input.File == nil) {
		return "", argumentInvalidError("exactly-one-required", protocol.Object{"argument": "value|file"})
	}
	if input.Value != nil {
		return *input.Value, nil
	}
	limits := domainLimits()
	data, err := u.deps.Files.Read(*input.File, limits.Values.ValueBytes)
	if err != nil {
		return "", mapFileError(err, values.CodeLimitExceeded, "valueBytes", limits.Values.ValueBytes)
	}
	return string(data), nil
}

// AddValue 执行 `values add`。
func (u *UseCase) AddValue(
	ctx context.Context,
	input AddValueInput,
) (ValueMutationData, []protocol.Warning, error) {
	name, err := values.NormalizeName(input.Name)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	content, err := u.readValueContent(input.Content)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	limits := domainLimits()
	return u.mutateValues(ctx, valuesRequest{
		operation:  "add",
		name:       name,
		recordName: recordName,
		transform: func(current values.Set, updatedAt string) (values.Mutation, error) {
			return values.Add(current, values.Source{Name: name, Value: content, UpdatedAt: updatedAt}, limits)
		},
	})
}

// UpdateValue 执行 `values update`。
func (u *UseCase) UpdateValue(
	ctx context.Context,
	input UpdateValueInput,
) (ValueMutationData, []protocol.Warning, error) {
	name, err := values.NormalizeName(input.Name)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	content, err := u.readValueContent(input.Content)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	limits := domainLimits()
	return u.mutateValues(ctx, valuesRequest{
		operation:  "update",
		name:       name,
		recordName: recordName,
		transform: func(current values.Set, updatedAt string) (values.Mutation, error) {
			return values.Update(current, values.Source{Name: name, Value: content, UpdatedAt: updatedAt}, limits)
		},
	})
}

// RemoveValue 执行 `values remove`。
//
// w2x 不检查残留 Rule 引用：missing reference 继续按 Whistle 原生语义运行，也不生成 tombstone。
func (u *UseCase) RemoveValue(
	ctx context.Context,
	input RemoveValueInput,
) (ValueMutationData, []protocol.Warning, error) {
	name, err := values.NormalizeName(input.Name)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	limits := domainLimits()
	return u.mutateValues(ctx, valuesRequest{
		operation:  "remove",
		name:       name,
		recordName: recordName,
		transform: func(current values.Set, _ string) (values.Mutation, error) {
			return values.Remove(current, name, limits)
		},
	})
}

// mutateValues 是所有 Values mutation 的公共流程。
//
// 与 Rules 共用同一把 Session 锁、同一份 HEAD 和同一条物化路径（见 docs/config-state.md §3/§4）：本地 commit 之后
// 才写 Whistle，read-back 一致才推进 materialized。
func (u *UseCase) mutateValues(
	ctx context.Context,
	request valuesRequest,
) (ValueMutationData, []protocol.Warning, error) {
	recordName := ""
	if request.recordName != nil {
		recordName = *request.recordName
	}
	reference, err := valueReference(recordName, request.name)
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	var data ValueMutationData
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
		mutation, err := request.transform(loaded.values, u.now())
		if err != nil {
			return err
		}
		if err := validateCandidate(recordName, loaded.rules, mutation.Set); err != nil {
			return err
		}
		if err := u.reconcileRunning(ctx, current, recordName); err != nil {
			return err
		}
		revision := loaded.valuesRevision
		changed := mutation.Changed
		if changed {
			result, err := u.appendValues(current, recordName, mutation.Set, store.RevisionMeta{
				Operation:   store.OperationUpdate,
				OperationID: current.operationID,
				CreatedAt:   u.now(),
			})
			if err != nil {
				return err
			}
			revision = result.Revision.ValuesRevision
			changed = result.Changed
			if result.Changed {
				if err := u.materializeRunning(ctx, current, recordName); err != nil {
					return err
				}
			}
		} else if err := u.finishCleanupObligation(current, loaded); err != nil {
			return err
		}
		after, ok := findValue(mutation.Set, request.name)
		data = ValueMutationData{
			Operation:  request.operation,
			Scope:      scopeName(recordName),
			RecordName: recordName,
			Changed:    changed,
			Revision:   revision,
			ValueCount: len(mutation.Set.Values),
			Name:       request.name,
			Reference:  reference,
		}
		if ok {
			data.Bytes = after.Bytes
			data.Digest = after.Digest
			data.UpdatedAt = after.UpdatedAt
		}
		return nil
	})
	if err != nil {
		return ValueMutationData{}, nil, err
	}
	return data, warnings, nil
}

// ListValues 执行 `values list`。
func (u *UseCase) ListValues(ctx context.Context, input ListValuesInput) ([]ValueSummary, []protocol.Warning, error) {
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
	items := make([]ValueSummary, 0, len(loaded.values.Values))
	for _, value := range loaded.values.Values {
		summary, err := valueSummary(name, loaded.valuesRevision, value)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, summary)
	}
	return items, readWarnings(loaded), nil
}

// ShowValue 执行 `values show`。
func (u *UseCase) ShowValue(ctx context.Context, input ShowValueInput) (ValueShowData, []protocol.Warning, error) {
	_ = ctx
	name, err := values.NormalizeName(input.Name)
	if err != nil {
		return ValueShowData{}, nil, err
	}
	recordName, err := resolveRecordName(input.RecordName)
	if err != nil {
		return ValueShowData{}, nil, err
	}
	scope := ""
	if recordName != nil {
		scope = *recordName
	}
	state, err := u.readTarget()
	if err != nil {
		return ValueShowData{}, nil, err
	}
	if err := admitSession(state); err != nil {
		return ValueShowData{}, nil, err
	}
	loaded, err := u.loadContent(state, scope)
	if err != nil {
		return ValueShowData{}, nil, err
	}
	value, ok := findValue(loaded.values, name)
	if !ok {
		return ValueShowData{}, nil, valueNotFoundError(name)
	}
	summary, err := valueSummary(scope, loaded.valuesRevision, value)
	if err != nil {
		return ValueShowData{}, nil, err
	}
	return ValueShowData{ValueSummary: summary, Value: value.Value}, readWarnings(loaded), nil
}

// findValue 按 name 查找 canonical Value。
func findValue(set values.Set, name string) (values.Value, bool) {
	for _, value := range set.Values {
		if value.Name == name {
			return value, true
		}
	}
	return values.Value{}, false
}

// valueSummary 把 canonical Value 投影成公开 summary。
func valueSummary(recordName string, revision int, value values.Value) (ValueSummary, error) {
	reference, err := valueReference(recordName, value.Name)
	if err != nil {
		return ValueSummary{}, err
	}
	return ValueSummary{
		Scope:      scopeName(recordName),
		RecordName: recordName,
		Revision:   revision,
		Name:       value.Name,
		Reference:  reference,
		Bytes:      value.Bytes,
		Digest:     value.Digest,
		UpdatedAt:  value.UpdatedAt,
	}, nil
}

// valueNotFoundError 构造 VALUE_NOT_FOUND。
func valueNotFoundError(valueName string) error {
	return protocol.NewError(protocol.CategoryOperational, values.CodeNotFound, "Value does not exist",
		protocol.Object{"name": valueName})
}
