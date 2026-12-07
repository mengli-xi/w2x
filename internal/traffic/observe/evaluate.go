package observe

import (
	"sort"
	"time"

	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/source"
)

// evaluate 对一条 capture 做三值求值。
//
// hideResponseSide 为 true 时把响应侧字段（status / res.headers / res.body）一律当 unavailable：
// 这是“新记录先保守求值”的实现点。它只会把本可为 true/false 的结果降成 unknown，不会把 unknown
// 抬成 true/false；配合 DSL 没有取反（三值求值单调），后续拿到事实再求值就不会漏掉目标。
func (o *Observation) evaluate(record capture.Capture, hideResponseSide bool) (filter.Evaluation, error) {
	var fields filter.Fields = source.Fields(record)
	if hideResponseSide {
		fields = responseSideUnavailable{inner: fields}
	}
	return o.filter.Evaluate(o.ctx, fields)
}

// responseSideUnavailable 把响应侧字段强制成不可用，其余字段原样透传。
type responseSideUnavailable struct {
	inner filter.Fields
}

// FieldValue 见 filter.Fields。
func (r responseSideUnavailable) FieldValue(name filter.Field) filter.FieldValue {
	switch name {
	case filter.FieldStatus, filter.FieldResHeaders, filter.FieldResBody:
		return filter.UnavailableField()
	}
	return r.inner.FieldValue(name)
}

// bodyWaitable 判断一条终态记录是否应当进入 R30 的正文重读窗口。
//
// 四条排除：
//   - SSE：正文只在 frames 里，res 侧永远不会有 base64，等不到；
//   - body:false（Whistle 因超限整段丢弃正文）：不会再出现，等不到；
//   - aborted（请求/响应中断）：中断是终局事实，不会补齐正文；
//   - 正文不在 unavailable 状态：已经能读到字节（或按 framing 本来就没有正文），没有可等的缺失。
//
// 只有“确实有正文、当前记录却没有字节”（completeness 带 body-missing）才等。
func (o *Observation) bodyWaitable(record RecordResult) bool {
	if record.Sse || record.BodyDiscarded {
		return false
	}
	if record.Capture.Response == nil || record.Capture.State == capture.StateAborted {
		return false
	}
	if record.Capture.Response.Body.State != capture.BodyUnavailable {
		return false
	}
	return hasReason(record.Capture.Completeness, capture.ReasonBodyMissing)
}

// needsMoreFacts 判断一条“已看到终态提示”的记录是否值得在 R30 窗口内再读一次。
//
// 两种情况：
//   - 响应正文键缺失（bodyWaitable）：压缩响应几乎必然先写 endTime 再写解压后的正文；
//   - 完整读取里没有 endTime（终态提示与完整读取不一致）：不能把源侧的不一致当成“已经终态”，
//     但也不能无限重读，所以复用同一个有界窗口，窗口到点按当前事实交付。
func (o *Observation) needsMoreFacts(record RecordResult) bool {
	if o.bodyWaitable(record) {
		return true
	}
	return record.Capture.EndedAt == nil && record.Capture.State != capture.StateAborted
}

// hasReason 报告完整性事实里是否带某个 reason。
func hasReason(completeness capture.Completeness, reason capture.Reason) bool {
	for _, existing := range completeness.Reasons {
		if existing == reason {
			return true
		}
	}
	return false
}

// ensureCapacity 检查再加入一个 ID 是否仍在跟踪预算内。
//
// 预算覆盖候选、目标、已交付与诊断 ID 的并集：静默丢弃候选或诊断会让“没有匹配”变成无法证明的
// 结论，因此超限只能显式失败（OBSERVATION_CAPACITY_EXCEEDED）。
func (o *Observation) ensureCapacity(id string) error {
	if _, ok := o.entries[id]; ok {
		return nil
	}
	if _, ok := o.diagnostics[id]; ok {
		return nil
	}
	if o.trackedIDCount()+1 > o.limits.MaxTrackedIDs {
		return capacityError(o.limits.MaxTrackedIDs)
	}
	return nil
}

// trackedIDCount 返回候选、目标、已交付与诊断 ID 的并集大小。
func (o *Observation) trackedIDCount() int {
	count := len(o.entries)
	for id := range o.diagnostics {
		if _, ok := o.entries[id]; !ok {
			count++
		}
	}
	return count
}

// storeDiagnostics 记录一条 ID 的最新求值结果，供 summary.filterDiagnostics 使用。
//
// 按 ID 覆盖而不是按轮追加：同一请求的多轮求值只算一个 unknown，轮询次数不能变成请求数。
func (o *Observation) storeDiagnostics(id string, evaluation filter.Evaluation) error {
	if evaluation.Value != filter.TruthUnknown {
		o.clearDiagnostics(id)
		return nil
	}
	if err := o.ensureCapacity(id); err != nil {
		return err
	}
	o.diagnostics[id] = evaluation
	return nil
}

// clearDiagnostics 丢弃一个 ID 的诊断事实（它的最终求值已能证明 true/false）。
func (o *Observation) clearDiagnostics(id string) { delete(o.diagnostics, id) }

// diagnosticsSummary 聚合 summary.filterDiagnostics。
//
// 输入按 ID 排序，保证两轮相同诊断事实得到同一结果（filter.AggregateDiagnostics 只做计数，
// 顺序稳定是为了输出可对账）。
func (o *Observation) diagnosticsSummary() filter.Diagnostics {
	ids := make([]string, 0, len(o.diagnostics))
	for id := range o.diagnostics {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	inputs := make([]filter.DiagnosticInput, 0, len(ids))
	for _, id := range ids {
		inputs = append(inputs, filter.DiagnosticInput{TrafficID: id, Evaluation: o.diagnostics[id]})
	}
	return filter.AggregateDiagnostics(inputs)
}

// mergeCompleteness 把一条已交付 item 的完整性并入 summary 聚合。
func (o *Observation) mergeCompleteness(completeness capture.Completeness) {
	if !completeness.Complete {
		o.summaryComplete = false
	}
	for _, reason := range completeness.Reasons {
		o.summaryReasons[reason] = true
	}
}

// pendingTargetIDs 返回尚未交付的锁定目标（按锁定顺序，有界）。
func (o *Observation) pendingTargetIDs() []string {
	targets := make([]*entry, 0, len(o.entries))
	for _, item := range o.entries {
		if item.role == roleTarget {
			targets = append(targets, item)
		}
	}
	sortEntries(targets)
	if len(targets) > o.limits.MaxPendingTargetIDs {
		targets = targets[:o.limits.MaxPendingTargetIDs]
	}
	ids := make([]string, 0, len(targets))
	for _, item := range targets {
		ids = append(ids, item.id)
	}
	return ids
}

// pendingCandidateCount 返回仍在跟踪的非终态候选数。
func (o *Observation) pendingCandidateCount() int {
	count := 0
	for _, item := range o.entries {
		if item.role == roleCandidate {
			count++
		}
	}
	return count
}

// summarySource 返回带观察侧 coverage reason 的 source DTO。
//
// source DTO 由调用方提供，本包只透传；唯一的改动是追加 R31 的 reason code：它表达的事实
// （重新锚定过）只有在观察层才知道。
func (o *Observation) summarySource() source.Source {
	result := o.source
	if len(o.coverageReasons) == 0 {
		return result
	}
	reasons := make([]string, 0, len(result.Coverage.ReasonCodes)+len(o.coverageReasons))
	reasons = append(reasons, result.Coverage.ReasonCodes...)
	for _, code := range o.coverageReasons {
		present := false
		for _, existing := range reasons {
			if existing == code {
				present = true
				break
			}
		}
		if !present {
			reasons = append(reasons, code)
		}
	}
	result.Coverage.ReasonCodes = reasons
	return result
}

// buildSummary 组装终态 summary。
func (o *Observation) buildSummary(reason SummaryReason, now time.Time) *Summary {
	reasons := make([]capture.Reason, 0, len(o.summaryReasons))
	for reason := range o.summaryReasons {
		reasons = append(reasons, reason)
	}
	summary := &Summary{
		Matched:           reason == SummaryMatched,
		Reason:            reason,
		RequestedCount:    o.count,
		MatchedCount:      o.delivered,
		WaitedMs:          waitedMs(o.readyAt, now),
		Source:            o.summarySource(),
		Completeness:      capture.FreezeCompleteness(o.summaryComplete, reasons),
		FilterDiagnostics: o.diagnosticsSummary(),
		Stats:             o.stats,
	}
	if reason == SummaryTimeout {
		// timeout 是成功结束（exit 0）：给出有界的“还没收齐什么”，让 Agent 决定重试还是换条件。
		summary.PendingTargetIDs = o.pendingTargetIDs()
		summary.PendingCandidateCount = o.pendingCandidateCount()
	}
	return summary
}

// waitedMs 返回从 ready 起实际等待的毫秒数（不会为负）。
func waitedMs(readyAt, now time.Time) int64 {
	elapsed := now.Sub(readyAt)
	if elapsed < 0 {
		return 0
	}
	return elapsed.Milliseconds()
}
