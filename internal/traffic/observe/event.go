package observe

import (
	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/source"
)

// EventKind 是 Apply 产出的事件种类。
type EventKind string

const (
	// EventItem 是一条可交付的终态 item（traffic + observation）。
	EventItem EventKind = "item"
	// EventWarning 是观察级 warning（目前只有 R28 的 TRAFFIC_HTTPS_NOT_DECRYPTED）。
	EventWarning EventKind = "warning"
	// EventSummary 是唯一的成功结束事件；收到它之后 Done() 为 true。
	EventSummary EventKind = "summary"
	// EventFailure 是唯一的失败结束事件；已交付的 item 不会被改写成成功观察。
	EventFailure EventKind = "failure"
)

// Event 是 Apply 产出的一件事。
//
// 只有与 Kind 对应的字段有效：item 用 Item，warning 用 Warning，summary 用 Summary，failure 用
// Failure。指针字段用来区分“没有”。
type Event struct {
	// Kind 是事件种类。
	Kind EventKind
	// Item 是 EventItem 的交付内容。
	Item *Item
	// Warning 是 EventWarning 的诊断。
	Warning *protocol.Warning
	// Summary 是 EventSummary 的终态事实。
	Summary *Summary
	// Failure 是 EventFailure 的稳定错误。
	Failure *protocol.Error
}

// Item 是一条终态流量 item。
//
// Capture 是完整读取（含正文）后的规范化结果，调用方投影并输出后即可丢弃；本包在交付后不保留它，
// 因此“交付即释放正文”由结构保证，不依赖调用方配合。
type Item struct {
	// Capture 是归一化后的终态记录。
	Capture capture.Capture
	// Observation 是本次观察对该条记录的定位事实。
	Observation ItemObservation
}

// ItemObservation 是 item.observation 的形状（COMMANDS §3.1）。
//
// 它不替代 traffic 原有字段：selectedByFilter 只说明曾满足定位条件，finalFilterResult 单独报告
// 最终版本的求值结果，避免“换一条请求凑预期”。
type ItemObservation struct {
	// SelectionIndex 是锁定顺序（从 0 开始），与交付顺序无关。
	SelectionIndex int `json:"selectionIndex"`
	// FirstMatchedAt 是首次求值为 true 的时刻（UTC 毫秒）。
	FirstMatchedAt string `json:"firstMatchedAt"`
	// SelectedByFilter 恒为 true：本包只交付按过滤式锁定的目标。
	SelectedByFilter bool `json:"selectedByFilter"`
	// FinalFilterResult 是终态完整记录的过滤求值结果（true/false/unknown）。
	FinalFilterResult filter.Truth `json:"finalFilterResult"`
}

// SummaryReason 是成功结束的原因（COMMANDS §3.1 的 summary.reason）。
type SummaryReason string

const (
	// SummaryMatched 表示收齐了 requestedCount 个交付。
	SummaryMatched SummaryReason = "matched"
	// SummaryTimeout 表示到 timeout 仍未收齐；这是成功结束（exit 0），不是故障。
	SummaryTimeout SummaryReason = "timeout"
)

// Summary 是观察的终态事实（summary item 的 summary 字段）。
//
// 全源覆盖由 Source.Coverage 表达，Completeness 只是本次实际观察事实（交付 item 完整性）的聚合：
// complete=true 不能读成“全量零遗漏”。
type Summary struct {
	// Matched 表示收齐了所需数量的目标最终结果，不是业务通过。
	Matched bool `json:"matched"`
	// Reason 是 matched 或 timeout。
	Reason SummaryReason `json:"reason"`
	// RequestedCount 是 `--count`。
	RequestedCount int `json:"requestedCount"`
	// MatchedCount 是已交付最终结果的条数（不是仅锁定或仅看到 endTime）。
	MatchedCount int `json:"matchedCount"`
	// WaitedMs 是从 ready 起实际等待的毫秒数。
	WaitedMs int64 `json:"waitedMs"`
	// Source 是调用方提供的 source DTO，原样透传（observation 侧 coverage reason 已并入）。
	Source source.Source `json:"source"`
	// Completeness 是已交付 item 完整性的聚合。
	Completeness capture.Completeness `json:"completeness"`
	// FilterDiagnostics 是按 trafficId 去重后的 unknown 诊断。
	FilterDiagnostics filter.Diagnostics `json:"filterDiagnostics"`
	// Stats 是本次观察的计数。
	Stats Stats `json:"stats"`
	// PendingTargetIDs 只在 timeout 时给出：尚未交付的锁定目标（按锁定顺序，有界）。
	PendingTargetIDs []string `json:"pendingTargetIds,omitempty"`
	// PendingCandidateCount 只在 timeout 时给出非零值。
	PendingCandidateCount int `json:"pendingCandidateCount,omitempty"`
}

// Stats 是本次观察的计数事实（summary.stats）。
//
// 统计只覆盖本观察，不是 Session 全量流失率。
type Stats struct {
	// SelectedTargets 是锁定过的目标数（含已交付）。
	SelectedTargets int `json:"selectedTargets"`
	// DeliveredTargets 是已交付目标数。
	DeliveredTargets int `json:"deliveredTargets"`
	// CandidateMissingBeforeTerminal 是终态完整记录尚未读到就消失的候选数（含仅收到终态提示）。
	CandidateMissingBeforeTerminal int `json:"candidateMissingBeforeTerminal"`
	// TargetMissingBeforeTerminal 是交付前消失的目标数（触发 TRAFFIC_TARGET_LOST）。
	TargetMissingBeforeTerminal int `json:"targetMissingBeforeTerminal"`
	// EvictedAfterTerminal 是交付后被缓存淘汰的目标数（只计数）。
	EvictedAfterTerminal int `json:"evictedAfterTerminal"`
	// TunnelsSkipped 是按 R28 跳过的 CONNECT 记录数。
	TunnelsSkipped int `json:"tunnelsSkipped"`
	// Polls 是调用方喂入的请求数。
	Polls int `json:"polls"`
	// ReadBytes 是调用方喂入的读取字节数。
	ReadBytes int64 `json:"readBytes"`
	// PushedDown 表示本次观察是否向下推过 URL 条件。
	PushedDown bool `json:"pushedDown"`
}

// Snapshot 是任意时刻的观察计数快照。
//
// 失败路径没有 summary，调用方用它在 failed end 的 meta 里报告有界观察事实（COMMANDS §3.1）。
type Snapshot struct {
	// Stats 是当前计数。
	Stats Stats `json:"stats"`
	// PendingTargetIDs 是尚未交付的锁定目标（按锁定顺序，有界）。
	PendingTargetIDs []string `json:"pendingTargetIds,omitempty"`
	// PendingCandidateCount 是仍在跟踪的非终态候选数。
	PendingCandidateCount int `json:"pendingCandidateCount,omitempty"`
	// CoverageReasons 是观察侧追加的 coverage reason code（R31）。
	CoverageReasons []string `json:"coverageReasonCodes,omitempty"`
}

// Snapshot 返回当前观察计数（不改状态）。
func (o *Observation) Snapshot() Snapshot {
	return Snapshot{
		Stats:                 o.stats,
		PendingTargetIDs:      o.pendingTargetIDs(),
		PendingCandidateCount: o.pendingCandidateCount(),
		CoverageReasons:       o.CoverageReasons(),
	}
}

// CoverageReasons 返回观察侧追加的 coverage reason code（固定顺序，副本）。
//
// 只有 R31 的 anchor-evicted-reanchored 会出现在这里。Summary.Source 已经把它并入
// source.coverage.reasonCodes；失败路径请把它追加到 failed end meta 的 source 里。
func (o *Observation) CoverageReasons() []string {
	if len(o.coverageReasons) == 0 {
		return nil
	}
	return append([]string(nil), o.coverageReasons...)
}

// Source 返回最近一次读取的 source DTO（含 observation 侧 coverage reason）。
//
// ok 为 false 表示调用方还没有喂入过 source：此时不能凭空构造 source，调用方应省略该字段。
func (o *Observation) Source() (source.Source, bool) {
	if !o.hasSource {
		return source.Source{}, false
	}
	return o.summarySource(), true
}

// Failure 返回观察的失败事实；没有失败时为 nil。
func (o *Observation) Failure() *protocol.Error { return o.failure }
