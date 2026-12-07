package store

import (
	"encoding/json"

	"w2x/internal/config/name"
	"w2x/internal/config/origin"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// RuleOperation 是 immutable Rule revision 的来源操作。
//
// 它是封闭枚举：未知操作说明写者绕过了 mutation 层，读取时 fail closed，而不是按“未知但大概无害”
// 继续使用。
type RuleOperation string

const (
	// OperationInit 是 revision 0 的初始化操作。
	OperationInit RuleOperation = "init"
	// OperationAdd 表示新增一个 Rule。
	OperationAdd RuleOperation = "add"
	// OperationUpdate 表示整块替换一个 Rule。
	OperationUpdate RuleOperation = "update"
	// OperationRemove 表示删除一个 Rule。
	OperationRemove RuleOperation = "remove"
	// OperationApply 表示来自 `rules apply`（replace/merge）。
	OperationApply RuleOperation = "apply"
	// OperationClear 表示清空 scope。
	OperationClear RuleOperation = "clear"
	// OperationReset 表示恢复到某个 Round 的起始 revision。
	OperationReset RuleOperation = "reset"
)

// ApplyMode 是 `rules apply` 的两种整批语义。
type ApplyMode string

const (
	// ApplyModeReplace 表示把输入当作完整 desired state。
	ApplyModeReplace ApplyMode = "replace"
	// ApplyModeMerge 表示原子 upsert。
	ApplyModeMerge ApplyMode = "merge"
)

// validRuleOperation 判断操作是否属于封闭枚举。
func validRuleOperation(operation RuleOperation) bool {
	switch operation {
	case OperationInit, OperationAdd, OperationUpdate, OperationRemove, OperationApply, OperationClear, OperationReset:
		return true
	default:
		return false
	}
}

// ruleRevisionSchemaVersion 为 Rule 增加来源；HEAD 版本不随不可变内容一起升级。
const ruleRevisionSchemaVersion = 4

// valueSnapshotSchemaVersion 为 Value 快照增加来源；HEAD 仍为 v2。
const valueSnapshotSchemaVersion = 3

// RuleRevision 是一条 immutable Rule revision 的 canonical 内容。
//
// 可选字段只在对应操作下出现：apply 必带 ApplyMode，reset 必带 RoundID 与 RestoredFromRevision。
// 这些交叉事实由 validate 校验，避免“看起来合法但语义矛盾”的 revision 进入历史。
type RuleRevision struct {
	// SchemaVersion 是 Rule revision 的格式版本；新版固定为 4，旧无版本/v3 格式只读升级。
	SchemaVersion int `json:"schemaVersion"`
	// LastSequence 是 RuleSet 写入序号的持久高水位，删除后保留。
	LastSequence uint64 `json:"lastSequence"`
	// Revision 是单调递增的 revision 编号；0 只用于 init。
	Revision int `json:"revision"`
	// Rules 是 canonical RuleSet 内容。
	Rules []rules.Rule `json:"rules"`
	// Operation 是产生该 revision 的操作。
	Operation RuleOperation `json:"operation"`
	// OperationID 是产生该 revision 的命令 operation ID。
	OperationID string `json:"operationId"`
	// CreatedAt 是 canonical UTC 时间戳。
	CreatedAt string `json:"createdAt"`
	// RoundID 只在 reset 时出现，记录来源 Round。
	RoundID string `json:"roundId,omitempty"`
	// ApplyMode 只在 apply 时出现。
	ApplyMode ApplyMode `json:"applyMode,omitempty"`
	// RestoredFromRevision 只在 reset 时出现。
	RestoredFromRevision *int `json:"restoredFromRevision,omitempty"`
}

// RevisionInput 是发布一条新 immutable revision 的调用参数。
type RevisionInput struct {
	// Revision 是新 revision 编号，必须等于当前 desired.rulesRevision + 1（0 用于初始化）。
	Revision int
	// Rules 是 canonical 内容。
	Rules rules.Set
	// Operation 是来源操作。
	Operation RuleOperation
	// OperationID 是命令 operation ID（UUID v4）。
	OperationID string
	// CreatedAt 是 canonical UTC 时间戳。
	CreatedAt string
	// RoundID 只在 Operation 为 reset 时给出。
	RoundID string
	// ApplyMode 只在 Operation 为 apply 时给出。
	ApplyMode ApplyMode
	// RestoredFromRevision 只在 Operation 为 reset 时给出。
	RestoredFromRevision *int
}

// ValueSnapshot 是一个 scope 在某 revision 的 canonical Value 内容。
//
// 快照只保存 logical name、canonical value 与 updatedAt；bytes/digest 由内容确定性派生，不落盘。
type ValueSnapshot struct {
	// SchemaVersion 写出固定为 3，旧 v2 只读升级。
	SchemaVersion int `json:"schemaVersion"`
	// Revision 是快照编号。
	Revision int `json:"revision"`
	// Values 是按 name 升序的 Value 内容。
	Values []ValueItem `json:"values"`
}

// ValueItem 是快照中的一条 Value。
type ValueItem struct {
	// Origin 为注入 Value 的来源；旧快照读为自有内容。
	Origin origin.Profile `json:"origin,omitzero"`
	// Name 是 logical name。
	Name string `json:"name"`
	// Value 是 canonical 正文。
	Value string `json:"value"`
	// UpdatedAt 是最近一次内容变化时间。
	UpdatedAt string `json:"updatedAt"`
}

// Set 把快照转换成 canonical ValueSet。
//
// 转换使用 values.Canonicalize（不套用当前 limits）：历史快照可能由更宽松的配置写入，用当前上限
// 重算会把曾经合法的数据判成损坏。bytes/digest 在这里按内容重新派生，因此被篡改的元数据不可能
// 通过校验。
func (s ValueSnapshot) Set() (values.Set, error) {
	items := make([]values.Value, 0, len(s.Values))
	for _, item := range s.Values {
		items = append(items, values.Value{
			Origin:    item.Origin,
			Name:      item.Name,
			Value:     item.Value,
			Bytes:     len(item.Value),
			Digest:    values.Digest(item.Value),
			UpdatedAt: item.UpdatedAt,
		})
	}
	canonical, err := values.Canonicalize(values.Set{Values: items})
	if err != nil {
		return values.Set{}, stateInvalidError("$.values", "VALUE_SNAPSHOT_INVALID")
	}
	return canonical, nil
}

// encodeSessionHead 输出 canonical HEAD 字节（末尾一个 LF）。
func encodeSessionHead(head SessionHead) ([]byte, error) {
	normalized, err := normalizeSessionHead(head)
	if err != nil {
		return nil, err
	}
	return encodeJSON(normalized)
}

// decodeSessionHead 严格解析 Session HEAD。
func decodeSessionHead(data []byte) (SessionHead, error) {
	var head SessionHead
	if err := storage.DecodeStrictJSON(data, &head); err != nil {
		return SessionHead{}, stateInvalidError("$", "HEAD_SCHEMA_INVALID")
	}
	return normalizeSessionHead(head)
}

// normalizeSessionHead 校验并规范化 Session HEAD。
//
// 它是唯一的合法性判定点：编码与解码都经过这里，因此“能写出去的 HEAD”与“能被接受的 HEAD”不会
// 各有一套规则。
func normalizeSessionHead(head SessionHead) (SessionHead, error) {
	if head.SchemaVersion != SchemaVersion {
		return SessionHead{}, stateInvalidError("$.schemaVersion", "SCHEMA_VERSION_UNSUPPORTED")
	}
	desired, err := normalizeContentRevision(head.Desired, "$.desired")
	if err != nil {
		return SessionHead{}, err
	}
	var materialized *ContentRevision
	if head.Materialized != nil {
		value, err := normalizeContentRevision(*head.Materialized, "$.materialized")
		if err != nil {
			return SessionHead{}, err
		}
		if value.RulesRevision > desired.RulesRevision || value.ValuesRevision > desired.ValuesRevision {
			return SessionHead{}, stateInvalidError("$.materialized", "MATERIALIZED_AHEAD_OF_DESIRED")
		}
		materialized = &value
	}
	materializedValues := -1
	if materialized != nil {
		materializedValues = materialized.ValuesRevision
	}
	pending, err := normalizeValueCleanupPending(head.ValueCleanupPending, desired.ValuesRevision, materializedValues)
	if err != nil {
		return SessionHead{}, err
	}
	return SessionHead{
		SchemaVersion:        SchemaVersion,
		Desired:              desired,
		Materialized:         materialized,
		RecordCleanupPending: head.RecordCleanupPending,
		ValueCleanupPending:  pending,
	}, nil
}

// encodeRecordHead 输出 canonical Record HEAD 字节。
func encodeRecordHead(head RecordHead) ([]byte, error) {
	normalized, err := normalizeRecordHead(head)
	if err != nil {
		return nil, err
	}
	return encodeJSON(normalized)
}

// decodeRecordHead 严格解析 Record HEAD。
func decodeRecordHead(data []byte) (RecordHead, error) {
	var head RecordHead
	if err := storage.DecodeStrictJSON(data, &head); err != nil {
		return RecordHead{}, stateInvalidError("$", "HEAD_SCHEMA_INVALID")
	}
	return normalizeRecordHead(head)
}

// normalizeRecordHead 校验并规范化 Record HEAD。
func normalizeRecordHead(head RecordHead) (RecordHead, error) {
	if head.SchemaVersion != SchemaVersion {
		return RecordHead{}, stateInvalidError("$.schemaVersion", "SCHEMA_VERSION_UNSUPPORTED")
	}
	desired, err := normalizeContentRevision(head.Desired, "$.desired")
	if err != nil {
		return RecordHead{}, err
	}
	materializedValues := -1
	var active *RecordActiveRound
	if head.ActiveRound != nil {
		if !session.ValidSessionID(head.ActiveRound.RoundID) {
			return RecordHead{}, stateInvalidError("$.activeRound.roundId", "ROUND_ID_INVALID")
		}
		round := RecordActiveRound{RoundID: head.ActiveRound.RoundID}
		if head.ActiveRound.Materialized != nil {
			value, err := normalizeContentRevision(*head.ActiveRound.Materialized, "$.activeRound.materialized")
			if err != nil {
				return RecordHead{}, err
			}
			if value.RulesRevision > desired.RulesRevision || value.ValuesRevision > desired.ValuesRevision {
				return RecordHead{}, stateInvalidError("$.activeRound.materialized", "MATERIALIZED_AHEAD_OF_DESIRED")
			}
			round.Materialized = &value
			materializedValues = value.ValuesRevision
		}
		active = &round
	}
	pending, err := normalizeValueCleanupPending(head.ValueCleanupPending, desired.ValuesRevision, materializedValues)
	if err != nil {
		return RecordHead{}, err
	}
	return RecordHead{
		SchemaVersion:       SchemaVersion,
		Desired:             desired,
		ActiveRound:         active,
		ValueCleanupPending: pending,
	}, nil
}

// normalizeContentRevision 校验一个组合的两个 revision 编号。
func normalizeContentRevision(value ContentRevision, field string) (ContentRevision, error) {
	if value.RulesRevision < 0 || value.ValuesRevision < 0 {
		return ContentRevision{}, stateInvalidError(field, "REVISION_INVALID")
	}
	return value, nil
}

// normalizeValueCleanupPending 校验退休义务列表。
//
// 契约固定 1–2 项、严格升序，且每项都是“已经不再被 desired 或 materialized 引用”的编号：这样的
// 列表是可精确重放的删除义务，而不是额外的历史引用或任意扫描授权。
func normalizeValueCleanupPending(items []int, desiredValues, materializedValues int) ([]int, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) > 2 {
		return nil, stateInvalidError("$.valueCleanupPending", "CLEANUP_LIST_TOO_LONG")
	}
	result := make([]int, 0, len(items))
	previous := -1
	for _, revision := range items {
		if revision < 0 {
			return nil, stateInvalidError("$.valueCleanupPending", "REVISION_INVALID")
		}
		if revision <= previous {
			return nil, stateInvalidError("$.valueCleanupPending", "CLEANUP_LIST_NOT_ASCENDING")
		}
		if revision >= desiredValues {
			return nil, stateInvalidError("$.valueCleanupPending", "CLEANUP_REVISION_STILL_DESIRED")
		}
		if revision == materializedValues {
			return nil, stateInvalidError("$.valueCleanupPending", "CLEANUP_REVISION_STILL_MATERIALIZED")
		}
		previous = revision
		result = append(result, revision)
	}
	return result, nil
}

// encodeRuleRevision 输出 canonical revision 字节。
func encodeRuleRevision(revision RuleRevision) ([]byte, error) {
	normalized, err := normalizeRuleRevision(revision)
	if err != nil {
		return nil, err
	}
	return encodeJSON(normalized)
}

// decodeRuleRevision 严格解析 revision 文件。
func decodeRuleRevision(data []byte) (RuleRevision, error) {
	// 先严格校验完整形状，再检查字段是否缺失：不能把新版的零优先级和旧版缺省混淆。
	var revision RuleRevision
	if err := storage.DecodeStrictJSON(data, &revision); err != nil {
		return RuleRevision{}, stateInvalidError("$", "REVISION_SCHEMA_INVALID")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return RuleRevision{}, stateInvalidError("$", "REVISION_SCHEMA_INVALID")
	}
	_, versioned := fields["schemaVersion"]
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(fields["rules"], &items); err != nil {
		return RuleRevision{}, stateInvalidError("$.rules", "RULES_INVALID")
	}
	if !versioned || revision.SchemaVersion == 3 {
		for _, item := range items {
			if _, exists := item["origin"]; exists {
				return RuleRevision{}, stateInvalidError("$.rules", "RULES_INVALID")
			}
		}
	}
	if !versioned {
		if _, exists := fields["lastSequence"]; exists {
			return RuleRevision{}, stateInvalidError("$", "REVISION_SCHEMA_INVALID")
		}
		for _, item := range items {
			if _, exists := item["priority"]; exists {
				return RuleRevision{}, stateInvalidError("$.rules", "RULES_INVALID")
			}
			if _, exists := item["sequence"]; exists {
				return RuleRevision{}, stateInvalidError("$.rules", "RULES_INVALID")
			}
		}
		// 已交付格式按名字生效。只在内存建立编号，不改写不可变旧 revision。
		set, err := rules.UpgradeLegacy(revision.Rules)
		if err != nil {
			return RuleRevision{}, stateInvalidError("$.rules", "RULES_INVALID")
		}
		revision.Rules, revision.LastSequence = set.Rules, set.LastSequence
		revision.SchemaVersion = ruleRevisionSchemaVersion
	} else {
		if revision.SchemaVersion != 3 && revision.SchemaVersion != ruleRevisionSchemaVersion {
			return RuleRevision{}, stateInvalidError("$.schemaVersion", "SCHEMA_VERSION_UNSUPPORTED")
		}
		if raw, exists := fields["lastSequence"]; !exists || string(raw) == "null" {
			return RuleRevision{}, stateInvalidError("$.lastSequence", "SEQUENCE_INVALID")
		}
		for _, item := range items {
			for _, field := range []string{"priority", "sequence"} {
				if raw, exists := item[field]; !exists || string(raw) == "null" {
					return RuleRevision{}, stateInvalidError("$.rules", "RULES_INVALID")
				}
			}
		}
	}
	revision.SchemaVersion = ruleRevisionSchemaVersion
	return normalizeRuleRevision(revision)
}

// normalizeRuleRevision 校验 revision 的 schema 与操作交叉事实。
func normalizeRuleRevision(revision RuleRevision) (RuleRevision, error) {
	if revision.SchemaVersion != ruleRevisionSchemaVersion {
		return RuleRevision{}, stateInvalidError("$.schemaVersion", "SCHEMA_VERSION_UNSUPPORTED")
	}
	if revision.Revision < 0 {
		return RuleRevision{}, stateInvalidError("$.revision", "REVISION_INVALID")
	}
	canonicalRules, err := rules.Canonicalize(rules.Set{Rules: revision.Rules, LastSequence: revision.LastSequence})
	if err != nil {
		return RuleRevision{}, stateInvalidError("$.rules", "RULES_INVALID")
	}
	if !validRuleOperation(revision.Operation) {
		return RuleRevision{}, stateInvalidError("$.operation", "OPERATION_INVALID")
	}
	if !session.ValidSessionID(revision.OperationID) {
		return RuleRevision{}, stateInvalidError("$.operationId", "OPERATION_ID_INVALID")
	}
	if !validTimestamp(revision.CreatedAt) {
		return RuleRevision{}, stateInvalidError("$.createdAt", "TIMESTAMP_INVALID")
	}
	hasApplyMode := revision.ApplyMode != ""
	hasRound := revision.RoundID != ""
	hasRestored := revision.RestoredFromRevision != nil
	if (revision.Operation == OperationApply) != hasApplyMode {
		return RuleRevision{}, stateInvalidError("$.applyMode", "OPERATION_MISMATCH")
	}
	if hasApplyMode && revision.ApplyMode != ApplyModeReplace && revision.ApplyMode != ApplyModeMerge {
		return RuleRevision{}, stateInvalidError("$.applyMode", "APPLY_MODE_INVALID")
	}
	if (revision.Operation == OperationInit) != (revision.Revision == 0) {
		return RuleRevision{}, stateInvalidError("$.operation", "INIT_REVISION_MISMATCH")
	}
	if revision.Operation == OperationInit && ((len(canonicalRules.Rules) == 0 && revision.LastSequence != 0) || hasRound || hasApplyMode || hasRestored) {
		return RuleRevision{}, stateInvalidError("$.operation", "INIT_CONTENT_INVALID")
	}
	if revision.Operation == OperationReset {
		if !hasRound || !hasRestored {
			return RuleRevision{}, stateInvalidError("$.restoredFromRevision", "OPERATION_MISMATCH")
		}
		if !session.ValidSessionID(revision.RoundID) {
			return RuleRevision{}, stateInvalidError("$.roundId", "ROUND_ID_INVALID")
		}
		if *revision.RestoredFromRevision < 0 || *revision.RestoredFromRevision >= revision.Revision {
			return RuleRevision{}, stateInvalidError("$.restoredFromRevision", "RESTORED_REVISION_INVALID")
		}
	} else if hasRound || hasRestored {
		return RuleRevision{}, stateInvalidError("$.operation", "OPERATION_MISMATCH")
	}
	if revision.Operation == OperationInit {
		for _, r := range canonicalRules.Rules {
			if r.Origin.IsZero() {
				return RuleRevision{}, stateInvalidError("$.rules", "INIT_CONTENT_INVALID")
			}
		}
	}
	normalized := RuleRevision{
		SchemaVersion:        ruleRevisionSchemaVersion,
		LastSequence:         revision.LastSequence,
		Revision:             revision.Revision,
		Rules:                canonicalRules.Rules,
		Operation:            revision.Operation,
		OperationID:          revision.OperationID,
		CreatedAt:            revision.CreatedAt,
		RoundID:              revision.RoundID,
		ApplyMode:            revision.ApplyMode,
		RestoredFromRevision: revision.RestoredFromRevision,
	}
	if normalized.Rules == nil {
		normalized.Rules = []rules.Rule{}
	}
	return normalized, nil
}

// encodeValueSnapshot 输出 canonical Value 快照字节。
func encodeValueSnapshot(snapshot ValueSnapshot) ([]byte, error) {
	if snapshot.Revision < 0 {
		return nil, stateInvalidError("$.revision", "REVISION_INVALID")
	}
	canonical, err := values.Canonicalize(values.Set{Values: buildValues(snapshot)})
	if err != nil {
		return nil, stateInvalidError("$.values", "VALUE_SNAPSHOT_INVALID")
	}
	items := make([]ValueItem, 0, len(canonical.Values))
	for _, item := range canonical.Values {
		items = append(items, ValueItem{Name: item.Name, Value: item.Value, UpdatedAt: item.UpdatedAt, Origin: item.Origin})
	}
	return encodeJSON(ValueSnapshot{SchemaVersion: valueSnapshotSchemaVersion, Revision: snapshot.Revision, Values: items})
}

// decodeValueSnapshot 严格解析 Value 快照。
func decodeValueSnapshot(data []byte) (ValueSnapshot, error) {
	var snapshot ValueSnapshot
	if err := storage.DecodeStrictJSON(data, &snapshot); err != nil {
		return ValueSnapshot{}, stateInvalidError("$", "VALUE_SNAPSHOT_SCHEMA_INVALID")
	}
	if snapshot.SchemaVersion == SchemaVersion {
		var wire struct {
			Values []map[string]json.RawMessage `json:"values"`
		}
		if err := json.Unmarshal(data, &wire); err != nil {
			return ValueSnapshot{}, stateInvalidError("$", "VALUE_SNAPSHOT_SCHEMA_INVALID")
		}
		for _, item := range wire.Values {
			if _, exists := item["origin"]; exists {
				return ValueSnapshot{}, stateInvalidError("$.values", "VALUE_SNAPSHOT_SCHEMA_INVALID")
			}
		}
		snapshot.SchemaVersion = valueSnapshotSchemaVersion
	}
	if snapshot.SchemaVersion != valueSnapshotSchemaVersion {
		return ValueSnapshot{}, stateInvalidError("$.schemaVersion", "SCHEMA_VERSION_UNSUPPORTED")
	}
	if snapshot.Revision < 0 {
		return ValueSnapshot{}, stateInvalidError("$.revision", "REVISION_INVALID")
	}
	if _, err := snapshot.Set(); err != nil {
		return ValueSnapshot{}, err
	}
	if snapshot.Values == nil {
		snapshot.Values = []ValueItem{}
	}
	return snapshot, nil
}

// buildValues 把快照条目转换成待校验的 canonical Value 列表。
func buildValues(snapshot ValueSnapshot) []values.Value {
	items := make([]values.Value, 0, len(snapshot.Values))
	for _, item := range snapshot.Values {
		items = append(items, values.Value{
			Origin:    item.Origin,
			Name:      item.Name,
			Value:     item.Value,
			Bytes:     len(item.Value),
			Digest:    values.Digest(item.Value),
			UpdatedAt: item.UpdatedAt,
		})
	}
	return items
}

// encodeRecordDefinition 输出 canonical record.json 字节。
func encodeRecordDefinition(definition RecordDefinition) ([]byte, error) {
	normalized, err := normalizeRecordDefinition(definition)
	if err != nil {
		return nil, err
	}
	data, err := encodeJSON(normalized)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxRecordDefinitionBytes {
		return nil, stateInvalidError("$", "RECORD_DEFINITION_TOO_LARGE")
	}
	return data, nil
}

// decodeRecordDefinition 严格解析 record.json。
func decodeRecordDefinition(data []byte) (RecordDefinition, error) {
	if len(data) > MaxRecordDefinitionBytes {
		return RecordDefinition{}, stateInvalidError("$", "RECORD_DEFINITION_TOO_LARGE")
	}
	var definition RecordDefinition
	if err := storage.DecodeStrictJSON(data, &definition); err != nil {
		return RecordDefinition{}, stateInvalidError("$", "RECORD_SCHEMA_INVALID")
	}
	return normalizeRecordDefinition(definition)
}

// normalizeRecordDefinition 校验定义自身的语法与交叉事实。
func normalizeRecordDefinition(definition RecordDefinition) (RecordDefinition, error) {
	if definition.SchemaVersion != 1 {
		return RecordDefinition{}, stateInvalidError("$.schemaVersion", "SCHEMA_VERSION_UNSUPPORTED")
	}
	if !session.ValidSessionID(definition.SessionID) {
		return RecordDefinition{}, stateInvalidError("$.sessionId", "SESSION_ID_INVALID")
	}
	if !name.ValidRecordName(definition.Name) {
		return RecordDefinition{}, stateInvalidError("$.name", "RECORD_NAME_INVALID")
	}
	if !validTimestamp(definition.CreatedAt) || !validTimestamp(definition.UpdatedAt) {
		return RecordDefinition{}, stateInvalidError("$.updatedAt", "TIMESTAMP_INVALID")
	}
	if definition.UpdatedAt < definition.CreatedAt {
		return RecordDefinition{}, stateInvalidError("$.updatedAt", "UPDATED_AT_BEFORE_CREATED")
	}
	if definition.Revision < 0 || definition.RoundCount < 0 {
		return RecordDefinition{}, stateInvalidError("$.revision", "COUNTER_INVALID")
	}
	if definition.NextSequence < 1 {
		return RecordDefinition{}, stateInvalidError("$.nextSequence", "COUNTER_INVALID")
	}
	if definition.RoundCount == 0 {
		if definition.LastRoundID != nil {
			return RecordDefinition{}, stateInvalidError("$.lastRoundId", "LAST_ROUND_WITHOUT_ROUNDS")
		}
	} else {
		if definition.LastRoundID == nil || !session.ValidSessionID(*definition.LastRoundID) {
			return RecordDefinition{}, stateInvalidError("$.lastRoundId", "LAST_ROUND_INVALID")
		}
	}
	return definition, nil
}

// encodeJSON 输出 canonical JSON 字节（末尾一个 LF）。
//
// 字段顺序由结构体定义决定，因此同一内容多次编码得到同一字节；这也是“内容相同不新增 revision”的
// 前提之一。
func encodeJSON(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, stateInvalidError("$", "JSON_ENCODE_FAILED")
	}
	return append(data, '\n'), nil
}
