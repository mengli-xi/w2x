package definition

import (
	"fmt"

	"w2x/internal/config/store"
	"w2x/internal/session"
)

// RoundSummary 是 Round 的公开投影（ADR 0017「工程默认」的 v2 字段集）。
//
// 它不包含 cursor、Store revision、saturated 或 completeness：DESIGN §6 已确认 Round 不再拥有流量，
// 这些字段没有可证明的事实来源。`status` 在 open Round 上来自 Session 指针的 phase，在终态来自账本。
type RoundSummary struct {
	// ID 是 Round 的不可变 UUID。
	ID string `json:"id"`
	// SessionID 是所属 Session。
	SessionID string `json:"sessionId"`
	// RecordName 是所属 Record。
	RecordName string `json:"recordName"`
	// Sequence 是该 Record 内单调递增的序号。
	Sequence int `json:"sequence"`
	// Status 是 registering/active/completing/aborting/stopped/aborted。
	Status string `json:"status"`
	// StartedAt 是开始时间。
	StartedAt string `json:"startedAt"`
	// StoppedAt 是终态时间；非终态为 null。
	StoppedAt *string `json:"stoppedAt"`
	// StartSessionRulesRevision 是开始时 Session Rules revision。
	StartSessionRulesRevision int `json:"startSessionRulesRevision"`
	// StartRecordRulesRevision 是开始时 Record Rules revision。
	StartRecordRulesRevision int `json:"startRecordRulesRevision"`
	// FinalRecordRulesRevision 是终态时的 Record Rules revision；非终态为 null。
	FinalRecordRulesRevision *int `json:"finalRecordRulesRevision"`
	// Termination 是结束原因；非终态为 null。
	Termination *RoundTerminationView `json:"termination"`
	// Cleanup 是终态时 Record active list 的清理事实；非终态为 null。
	Cleanup *RoundCleanupView `json:"cleanup"`
}

// RoundTerminationView 是终态结束原因。
type RoundTerminationView struct {
	// Cause 是 stop/user-abort/session-kill。
	Cause string `json:"cause"`
	// At 是结束时间。
	At string `json:"at"`
}

// RoundCleanupView 是终态清理事实。
type RoundCleanupView struct {
	// RecordRules 是 verified 或 deferred-to-next-start。
	RecordRules string `json:"recordRules"`
}

// RecordStartData 是 `record start` 的 data。
type RecordStartData struct {
	// Ready 表示局部规则已物化并读回验证；不表示已经建立流量观察边界。
	Ready bool `json:"ready"`
	// Record 是启动后的定义投影。
	Record RecordSummary `json:"record"`
	// Round 是本次 Round 的投影。
	Round RoundSummary `json:"round"`
}

// RecordRoundLifecycleData 是 `record stop`/`record abort` 的 data。
type RecordRoundLifecycleData struct {
	// Record 是收敛后的定义投影。
	Record RecordSummary `json:"record"`
	// Round 是终态 Round 的投影。
	Round RoundSummary `json:"round"`
}

// RecordRoundListItem 是 `record rounds` 的 item。
type RecordRoundListItem struct {
	// ItemType 固定为 round。
	ItemType string `json:"itemType"`
	// Round 是账本投影。
	Round RoundSummary `json:"round"`
}

// projectRound 把账本投影成公开 summary。
//
// phase 非 nil 表示这是 Session 指针上的 open Round：其 phase 是“这一轮现在处于什么阶段”的唯一权威，
// 账本可能还停留在最后一次确认的 registering/active。终态没有指针，status 直接来自账本。
func projectRound(ledger store.RoundLedger, phase *session.RoundPhase) RoundSummary {
	status := string(ledger.Status)
	if phase != nil {
		status = string(*phase)
	}
	summary := RoundSummary{
		ID:                        ledger.ID,
		SessionID:                 ledger.SessionID,
		RecordName:                ledger.RecordName,
		Sequence:                  ledger.Sequence,
		Status:                    status,
		StartedAt:                 ledger.StartedAt,
		StoppedAt:                 ledger.StoppedAt,
		StartSessionRulesRevision: ledger.StartSessionRulesRevision,
		StartRecordRulesRevision:  ledger.StartRecordRulesRevision,
		FinalRecordRulesRevision:  ledger.FinalRecordRulesRevision,
	}
	if ledger.Termination != nil {
		summary.Termination = &RoundTerminationView{
			Cause: string(ledger.Termination.Cause), At: ledger.Termination.At,
		}
	}
	if ledger.Cleanup != nil {
		summary.Cleanup = &RoundCleanupView{RecordRules: string(ledger.Cleanup.RecordRules)}
	}
	return summary
}

// RenderRecordStartText 渲染 `record start` 的 text 形式。
func RenderRecordStartText(data RecordStartData) string {
	ready := "false"
	if data.Ready {
		ready = "true"
	}
	return fmt.Sprintf("Record started: %s\nRound: %s\nReady: %s\n", data.Record.Name, data.Round.ID, ready)
}

// RenderRecordRoundLifecycleText 渲染 `record stop`/`record abort` 的 text 形式。
func RenderRecordRoundLifecycleText(operation string, data RecordRoundLifecycleData) string {
	return fmt.Sprintf("Record %s: %s\nRound: %s\nStatus: %s\n",
		operation, data.Record.Name, data.Round.ID, data.Round.Status)
}

// RenderRecordRoundItemText 渲染 `record rounds` 的 item 文本。
func RenderRecordRoundItemText(item RecordRoundListItem) string {
	text := fmt.Sprintf("Round: %s\nSequence: %d\nStatus: %s\n",
		item.Round.ID, item.Round.Sequence, item.Round.Status)
	if item.Round.Termination != nil {
		text += "Cause: " + item.Round.Termination.Cause + "\n"
	}
	return text
}
