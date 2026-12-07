package definition

import (
	"fmt"
	"strings"

	"w2x/internal/config/rules"
)

// RuleChanges 是一次 Rules mutation 的逐项计数，与公开 DTO 同形。
type RuleChanges struct {
	// Added 是新增的 name 数量。
	Added int `json:"added"`
	// Updated 是 name 已存在但正文、优先级或写入序号变化的数量。
	Updated int `json:"updated"`
	// Removed 是被删除的 name 数量。
	Removed int `json:"removed"`
}

// RulesMutationData 是 `rules apply/add/update/remove/clear` 的公开 data。
//
// `changed:false` 时三个 diff 计数都为 0，且不出现 roundId；正文与受影响 name 列表都不回显，
// 需要内容时用 `rules show/list`。
type RulesMutationData struct {
	// Operation 是 add/update/remove/apply/clear。
	Operation string `json:"operation"`
	// Scope 是 session 或 record。
	Scope string `json:"scope"`
	// RecordName 只在 Record scope 出现。
	RecordName string `json:"recordName,omitempty"`
	// Changed 表示是否创建了新 revision。
	Changed bool `json:"changed"`
	// Revision 是 mutation 后的目标 scope revision。
	Revision int `json:"revision"`
	// RuleCount 是 mutation 后的 Rule 总数。
	RuleCount int `json:"ruleCount"`
	// Changes 是按 name 与完整规则内容比较的计数。
	Changes RuleChanges `json:"changes"`
}

// RuleItem 是 `rules list/show` 的公共 item。
type RuleItem struct {
	// Profile 是注入来源的完整 selector；自有规则省略。
	Profile string `json:"profile,omitempty"`
	// Scope 是 session 或 record。
	Scope string `json:"scope"`
	// RecordName 只在 Record scope 出现。
	RecordName string `json:"recordName,omitempty"`
	// Revision 是读取时的 Rule revision。
	Revision int `json:"revision"`
	// Name 是 Rule name。
	Name string `json:"name"`
	// Value 是完整未脱敏的 canonical DSL block。
	Value string `json:"value"`
	// Priority 是层内相对优先级。
	Priority int `json:"priority"`
	// Layer 是参与排序的来源层（session 或 record）。
	Layer rules.Layer `json:"layer"`
}

// RulesRebuildData 是 `rules rebuild` 的公开 data。
type RulesRebuildData struct {
	// Operation 固定为 rebuild。
	Operation string `json:"operation"`
	// Changed 表示本次是否真的重写了 artifact。
	Changed bool `json:"changed"`
	// CheckedCount 是检查过的 managed artifact 数量。
	CheckedCount int `json:"checkedCount"`
	// RepairedCount 是被重写的 artifact 数量。
	RepairedCount int `json:"repairedCount"`
	// Verified 表示所有 expected artifact 在结束时都通过了 read-back。
	Verified bool `json:"verified"`
}

// ValueSummary 是 `values list` 的 item。
type ValueSummary struct {
	// Scope 是 session 或 record。
	Scope string `json:"scope"`
	// RecordName 只在 Record scope 出现。
	RecordName string `json:"recordName,omitempty"`
	// Revision 是读取时的 ValueSet revision。
	Revision int `json:"revision"`
	// Name 是 logical name。
	Name string `json:"name"`
	// Reference 是 scope-qualified 完整引用。
	Reference string `json:"reference"`
	// Bytes 是 canonical 正文的 UTF-8 字节数。
	Bytes int `json:"bytes"`
	// Digest 是 canonical 正文的 lowercase SHA-256。
	Digest string `json:"digest"`
	// UpdatedAt 是最近一次内容变化时间。
	UpdatedAt string `json:"updatedAt"`
}

// ValueShowData 是 `values show` 的 data（额外返回完整正文）。
type ValueShowData struct {
	ValueSummary
	// Value 是完整未脱敏的 canonical 正文。
	Value string `json:"value"`
}

// ValueMutationData 是 `values add/update/remove` 的公开 data。
type ValueMutationData struct {
	// Operation 是 add/update/remove。
	Operation string `json:"operation"`
	// Scope 是 session 或 record。
	Scope string `json:"scope"`
	// RecordName 只在 Record scope 出现。
	RecordName string `json:"recordName,omitempty"`
	// Changed 表示是否创建了新快照。
	Changed bool `json:"changed"`
	// Revision 是 mutation 后的 ValueSet revision。
	Revision int `json:"revision"`
	// ValueCount 是 mutation 后的 Value 总数。
	ValueCount int `json:"valueCount"`
	// Name 是本次操作的 logical name。
	Name string `json:"name"`
	// Reference 是 scope-qualified 完整引用。
	Reference string `json:"reference"`
	// Bytes/Digest/UpdatedAt 是 add/update 的 after-state；remove 省略。
	Bytes     int    `json:"bytes,omitempty"`
	Digest    string `json:"digest,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// RecordSummary 是 Record 定义的公开投影。
//
// 它不包含 Rule/Value 正文或本地路径；activeRoundId/lastRoundId 为 null 表示没有 Round（本版本
// 还没有 Round，Round 包会在同一形状里填真实值）。
type RecordSummary struct {
	// SessionID 是所属 Session UUID。
	SessionID string `json:"sessionId"`
	// Name 是 Record name。
	Name string `json:"name"`
	// CreatedAt 是创建时间。
	CreatedAt string `json:"createdAt"`
	// UpdatedAt 是最近定义变化时间。
	UpdatedAt string `json:"updatedAt"`
	// Revision 是定义 revision（计数器变化也推进）。
	Revision int `json:"revision"`
	// CurrentRulesRevision 是 Record Rule HEAD 的 desired rules revision。
	CurrentRulesRevision int `json:"currentRulesRevision"`
	// RoundCount 是 Record 已创建的 Round 数量。
	RoundCount int `json:"roundCount"`
	// ActiveRoundID 是 active Round ID；null 表示 idle。
	ActiveRoundID *string `json:"activeRoundId"`
	// LastRoundID 是最近一个 Round；null 表示没有历史。
	LastRoundID *string `json:"lastRoundId"`
}

// RecordCreateData 是 `record create` 的 data。
type RecordCreateData struct {
	// Changed 恒为 true：重复 name 返回 RECORD_NAME_IN_USE，不伪造幂等创建。
	Changed bool `json:"changed"`
	// Record 是创建后的定义投影。
	Record RecordSummary `json:"record"`
}

// RecordRemoveData 是 `record remove` 的 data。
type RecordRemoveData struct {
	// Changed 恒为 true。
	Changed bool `json:"changed"`
	// Record 是删除前的定义投影。
	Record RecordSummary `json:"record"`
	// DeletedRounds 是被级联删除的 Round 账本数量。
	DeletedRounds int `json:"deletedRounds"`
}

// RecordStatusData 是 `record status` 的 data。
//
// `activeRound` 只在目标 Record 当前有 open Round 时非 null；`lastRound` 是最近一个终态 Round。
type RecordStatusData struct {
	// Record 是定义投影。
	Record RecordSummary `json:"record"`
	// ActiveRound 是 open Round 视图；idle 时为 null。
	ActiveRound *RoundSummary `json:"activeRound"`
	// LastRound 是最近一个终态 Round 视图；没有历史时为 null。
	LastRound *RoundSummary `json:"lastRound"`
}

// RecordListItem 是 `record list` 的 item。
type RecordListItem struct {
	// ItemType 固定为 record。
	ItemType string `json:"itemType"`
	// Record 是定义投影。
	Record RecordSummary `json:"record"`
}

// RenderRulesMutationText 渲染 Rules mutation 的 text 形式。
func RenderRulesMutationText(data RulesMutationData) string {
	scope := data.Scope
	if data.RecordName != "" {
		scope += " " + data.RecordName
	}
	state := "unchanged"
	if data.Changed {
		state = "changed"
	}
	return fmt.Sprintf("Rules %s: %s\nScope: %s\nRevision: %d\nRule count: %d\nChanges: +%d ~%d -%d\n",
		data.Operation, state, scope, data.Revision, data.RuleCount,
		data.Changes.Added, data.Changes.Updated, data.Changes.Removed)
}

// RenderRuleItemText 渲染一个 Rule item 的 text 形式。
func RenderRuleItemText(item RuleItem) string {
	scope := item.Scope
	if item.RecordName != "" {
		scope += " " + item.RecordName
	}
	profileText := ""
	if item.Profile != "" {
		profileText = "Profile: " + item.Profile + "\n"
	}
	return profileText + fmt.Sprintf("Rule: %s\nScope: %s\nRevision: %d\nLayer: %s\nPriority: %d\nValue:\n%s\n", item.Name, scope, item.Revision, item.Layer, item.Priority, item.Value)
}

// RenderRulesRebuildText 渲染 rebuild 的 text 形式。
func RenderRulesRebuildText(data RulesRebuildData) string {
	verified := "unverified"
	if data.Verified {
		verified = "verified"
	}
	return fmt.Sprintf("Rules rebuild: %s\nChanged: %t\nChecked artifacts: %d\nRepaired artifacts: %d\n",
		verified, data.Changed, data.CheckedCount, data.RepairedCount)
}

// RenderValueMutationText 渲染 Values mutation 的 text 形式。
func RenderValueMutationText(data ValueMutationData) string {
	scope := data.Scope
	if data.RecordName != "" {
		scope += " " + data.RecordName
	}
	state := "unchanged"
	if data.Changed {
		state = "changed"
	}
	return fmt.Sprintf("Values %s: %s\nScope: %s\nRevision: %d\nValue count: %d\nName: %s\nReference: %s\n",
		data.Operation, state, scope, data.Revision, data.ValueCount, data.Name, data.Reference)
}

// RenderValueSummaryText 渲染一个 Value summary 的 text 形式（不含正文）。
func RenderValueSummaryText(item ValueSummary) string {
	scope := item.Scope
	if item.RecordName != "" {
		scope += " " + item.RecordName
	}
	lines := []string{
		"Value: " + item.Name,
		"Scope: " + scope,
		fmt.Sprintf("Revision: %d", item.Revision),
		"Reference: " + item.Reference,
		fmt.Sprintf("Bytes: %d", item.Bytes),
		"Digest: " + item.Digest,
		"Updated at: " + item.UpdatedAt,
	}
	return strings.Join(lines, "\n") + "\n"
}

// RenderValueShowText 渲染 `values show` 的 text 形式（含完整正文）。
func RenderValueShowText(data ValueShowData) string {
	return RenderValueSummaryText(data.ValueSummary) + "Value:\n" + data.Value + "\n"
}

// RenderRecordCreateText 渲染 `record create` 的 text 形式。
func RenderRecordCreateText(data RecordCreateData) string {
	return fmt.Sprintf("Record created: %s\nRules revision: %d\n", data.Record.Name, data.Record.CurrentRulesRevision)
}

// RenderRecordRemoveText 渲染 `record remove` 的 text 形式。
func RenderRecordRemoveText(data RecordRemoveData) string {
	return fmt.Sprintf("Record removed: %s\nDeleted rounds: %d\n", data.Record.Name, data.DeletedRounds)
}

// RenderRecordStatusText 渲染 `record status` 的 text 形式。
func RenderRecordStatusText(data RecordStatusData) string {
	lifecycle := "idle"
	if data.ActiveRound != nil {
		lifecycle = data.ActiveRound.Status + " (" + data.ActiveRound.ID + ")"
	}
	text := fmt.Sprintf("Record: %s\nLifecycle: %s\nRules revision: %d\nRounds: %d\n",
		data.Record.Name, lifecycle, data.Record.CurrentRulesRevision, data.Record.RoundCount)
	if data.LastRound != nil {
		text += fmt.Sprintf("Last round: %s (%s)\n", data.LastRound.ID, data.LastRound.Status)
	}
	return text
}

// RenderRecordListText 渲染一个 `record list` item 的 text 形式。
func RenderRecordListText(item RecordListItem) string {
	return fmt.Sprintf("Record: %s\nRules revision: %d\nRounds: %d\n",
		item.Record.Name, item.Record.CurrentRulesRevision, item.Record.RoundCount)
}
