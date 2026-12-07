package observe

import (
	"sort"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
)

// match 是本轮新求值为 true 的记录，等待统一排序填槽。
type match struct {
	// record 是读到的那条记录（含正文；填槽后立刻用于终态交付或丢弃）。
	record RecordResult
	// firstMatchedAt 是本次求值为 true 的时刻。
	firstMatchedAt time.Time
	// terminalAt 非零表示记录在发现/核对时就已终态，可以直接做最终求值与交付。
	terminalAt time.Time
}

// Apply 处理一轮读取结果，返回本轮要输出的事件。
//
// 每轮都必须调用，即使 Round 里没有任何结果：timeout 与正文重读窗口只在 Apply 判定。处理顺序
// 固定为「发现 → 存活核对 → 完整读取 → 填槽交付 → 收尾」，这样同一轮里新发现的记录不会因为处理
// 顺序多等一轮。
func (o *Observation) Apply(round Round, now time.Time) []Event {
	if o.finished {
		return nil
	}
	events := make([]Event, 0, 4)
	o.absorb(round)
	if round.Err != nil {
		return o.fail(round.Err, events)
	}

	// 先处理发现与存活核对：它们只更新状态与诊断。
	var matches []match
	for _, result := range round.Results {
		var err error
		switch result.Request.Kind {
		case ReadDiscovery:
			err = o.applyDiscovery(result, now, &events, &matches)
		case ReadRefresh:
			err = o.applyRefresh(result, now)
		case ReadAnchorProbe:
			err = o.applyAnchorProbe(result, now)
		default:
			// 完整读取留到下一段：它可能把候选提升为目标，必须与发现产生的匹配一起排序填槽。
			continue
		}
		if err != nil {
			return o.fail(err, events)
		}
	}
	// 再处理完整读取：目标直接交付，候选重新求值后进入本轮填槽。
	for _, result := range round.Results {
		switch result.Request.Kind {
		case ReadVerify, ReadFull, ReadBodyRetry:
		default:
			continue
		}
		if err := o.applyFullRead(result, now, &events, &matches); err != nil {
			return o.fail(err, events)
		}
	}
	// 填槽：每轮新得到 true 的记录按 startedAt DESC、ID DESC 填满剩余槽位。
	if err := o.selectMatches(matches, now, &events); err != nil {
		return o.fail(err, events)
	}
	// 收尾：先判收齐，再判 timeout（同一轮里刚好收齐时按 matched 结束）。
	if o.delivered >= o.count {
		events = append(events, Event{Kind: EventSummary, Summary: o.buildSummary(SummaryMatched, now)})
		o.finished = true
		return events
	}
	if !now.Before(o.deadline()) {
		events = append(events, Event{Kind: EventSummary, Summary: o.buildSummary(SummaryTimeout, now)})
		o.finished = true
	}
	return events
}

// absorb 累积调用方喂入的 source DTO 与计数增量。
func (o *Observation) absorb(round Round) {
	if round.Source.Kind != "" {
		o.source = round.Source
		o.hasSource = true
	}
	o.stats.Polls += round.Stats.Polls
	o.stats.ReadBytes += round.Stats.ReadBytes
	if round.Stats.PushedDown {
		o.stats.PushedDown = true
	}
}

// applyDiscovery 处理一次发现读取。
//
// 锚点缺失时整页不可信（Whistle 会静默回退到保留窗口开头），因此先按 R31 处理锚点，再决定是否把
// 这一页当作“起点之后的新记录”。
func (o *Observation) applyDiscovery(result ReadResult, now time.Time, events *[]Event, matches *[]match) error {
	if result.Request.CheckAnchor && !result.AnchorPresent {
		return o.handleAnchorMissing(result, now)
	}
	o.failedAnchorIDs = map[string]bool{}
	if result.Request.CheckAnchor && result.AnchorPresent && result.AnchorTime != nil {
		// 锚点核对的 data.composerTime 是这条记录最新的事实（契约 §15.1/§15.5）：设备安静下来后
		// 不会再从发现页读到锚点那条记录，不刷新就会拿“第一次看到时还在途”的旧事实去判老化。
		anchorEndedAt := time.Time{}
		if result.AnchorTime.EndedAt != nil {
			anchorEndedAt = result.AnchorTime.EndedAt.UTC()
		}
		o.noteSeen(result.Request.Cursor, true, anchorEndedAt)
	}
	o.lastDiscoveryAt = now
	// 满页说明 Whistle 还没扫到当时缓存末尾：立即续读。没有可推进锚点时不能设 backlog，
	// 否则会用同一个游标空转。
	//
	// “满页”必须按这一次实际使用的页大小判断：发现页 count 会按上一页的每条字节数估算调小，也可能
	// 被适配器因响应过大减半。拿配置页大小比较时，调小后的满页会被误判成“已到末尾”，本来该立即续读
	// 的一页要多等一个空闲周期。
	pageSize := result.PageSize
	if pageSize <= 0 {
		// 调用方没有给出实际页大小（例如只构造 Request 的测试）：退回请求值。
		pageSize = result.Request.Count
	}
	o.discoveryBacklog = len(result.NewIDs) >= pageSize && result.LastID != ""
	if result.LastID != "" {
		o.cursor = result.LastID
		o.checkAnchor = true
	}
	for _, id := range result.NewIDs {
		record, ok := result.Records[id]
		// 记下所有见过的 ID 及其终态事实（含不可用记录）：R31 重新锚定只能用自己见过、且仍在缓存
		// 的 ID，判断“被删能不能由老化解释”也只能用这里记下的 endTime。
		if ok {
			o.noteSeen(id, true, parseEndedAt(record.Capture.EndedAt))
		} else {
			o.noteSeen(id, false, time.Time{})
		}
		if o.knownID(id) || id == o.boundary.EndID {
			// 重新锚定可能重放已经读过的记录；边界记录本身也不算“边界之后”。
			continue
		}
		if !ok {
			// 适配器保证 newIds 里的记录一般都在；缺记录只可能是形状漂移，不能凭空造一条候选。
			continue
		}
		if o.beforeBoundary(record.Capture) {
			// 起点之前就已存在的旧请求：正常续读不会看到它们，只有 R31 从保留窗口开头续读才会翻到。
			continue
		}
		if err := o.considerDiscovered(record, now, events, matches); err != nil {
			return err
		}
	}
	return nil
}

// handleAnchorMissing 实现 R31：锚点被 Whistle 清理掉时的有条件重新锚定。
//
// 前提：仍需要发现目标（槽满后不再依赖尾游标，锚点丢失不报错，DESIGN §5.5），且上一次成功轮询距今
// 不到 2 分钟（设备长时间没有新请求时锚点会被清掉，但一条也没漏）。
//
// 判断依据只来自契约 §15.5/§15.6 的两种清理方式：老化（只删 endTime 超过 2 分钟的记录，在途记录
// 没有 endTime）与前缀截断（缓存达到 3×上限时按位置从旧往新删，连在途记录也删）。因此：
//   - 只要还有一条见过的 ID 在缓存里，清理就只删了更旧的位置，重新锚定到它不会漏请求；
//   - 一条都不剩时才看最新见过那条记录的终态事实（applyAnchorProbe → reanchorFromLatestSeen）。
//
// 存在性核对用一次轻量 ids 刷新批量确认（最近 ID 列表 ≤64，单次批量上限 100）。原来的实现按“最新
// 优先”逐条探测，每条都发一次请求，64 条全失败才报错，截断场景因此退化成 64 次往返。
func (o *Observation) handleAnchorMissing(result ReadResult, now time.Time) error {
	o.failedAnchorIDs[result.Request.Cursor] = true
	if !o.needsDiscovery() {
		return nil
	}
	if now.Sub(o.lastDiscoveryAt) >= o.limits.AnchorReanchorWindow {
		return boundaryLostError("poll-stale", o.reqCacheSize)
	}
	probe := make([]string, 0, len(o.recentIDs))
	for _, seen := range o.recentIDs {
		if o.failedAnchorIDs[seen.id] {
			// 锚点核对已经证明这一条没有 composerTime，重新锚定到它只会立刻再次失效（§15.6 的
			// abort(true) 清空捕获数据但保留记录），所以它不能当新锚点。
			continue
		}
		probe = append(probe, seen.id)
	}
	if len(probe) > o.limits.MaxReadBatch {
		probe = probe[:o.limits.MaxReadBatch]
	}
	if len(probe) == 0 {
		return o.reanchorFromLatestSeen(now)
	}
	o.anchorProbeIDs = probe
	return nil
}

// applyAnchorProbe 处理 R31 的锚点存在性核对结果。
//
// 最近见过的 ID 里只要还有一条在缓存里，就重新锚定到“最新仍存在”的那一条：Whistle 只删更旧的位置，
// 它之后的记录都还在，因此不会漏请求。一条都不剩时才用最新见过那条记录的终态事实判断。
func (o *Observation) applyAnchorProbe(result ReadResult, now time.Time) error {
	o.anchorProbeIDs = nil
	if !o.needsDiscovery() {
		return nil
	}
	present := make(map[string]bool, len(result.Liveness))
	for _, live := range result.Liveness {
		if live.Present {
			present[live.ID] = true
		}
	}
	// 顺序由我们自己的请求决定（最新优先），不依赖调用方填结果的顺序：存在性核对是批量请求，
	// 结果顺序不属于它的契约。
	for _, id := range result.Request.IDs {
		if present[id] {
			o.reanchor(id, now)
			return nil
		}
	}
	return o.reanchorFromLatestSeen(now)
}

// reanchorFromLatestSeen 在没有任何见过 ID 仍在缓存时，按最新见过记录的终态事实决定。
//
// 契约 §15.5/§15.6 的两条依据：
//   - 它已结束且 endTime 早于 now−2 分钟：老化清理正好会删掉它（老化只删结束超过 2 分钟的记录），
//     比它新的记录都还在保留窗口里；上一轮成功轮询距今不到 2 分钟（R31 条件 1），所以从保留窗口
//     开头续读、并跳过起点之前的旧请求，不会漏掉 ready 之后的任何请求。
//   - 它还在途、结束不到 2 分钟，或没有记录事实：老化删不掉它，只有前缀截断能（截断按位置删，
//     连在途记录也删），这说明可能有请求被截断而 w2x 没读到，必须报边界失效。
func (o *Observation) reanchorFromLatestSeen(now time.Time) error {
	latest, ok := o.latestSeenRecord()
	if !ok || latest.endedAt.IsZero() || now.Sub(latest.endedAt) <= CacheAgingThreshold {
		return boundaryLostError("anchor-truncated", o.reqCacheSize)
	}
	// 没有已见 ID 可用：游标回到“从缓存开头读”，由 Whistle 的静默回退给出保留窗口开头。
	o.cursor = ""
	o.checkAnchor = false
	o.discoveryBacklog = false
	o.lastDiscoveryAt = now
	o.addCoverageReason(ReasonAnchorEvictedReanchored)
	return nil
}

// reanchor 把发现游标移到一条刚被核对为仍在缓存的见过 ID 上。
//
// lastDiscoveryAt 一起前移：核对成功证明缓存此刻可读，下一次“轮询过期”判定必须从这一刻算，否则
// 连续两次重新锚定会被上一次的陈旧时刻误判成 poll-stale。
func (o *Observation) reanchor(id string, now time.Time) {
	o.cursor = id
	o.checkAnchor = true
	o.discoveryBacklog = false
	o.lastDiscoveryAt = now
	o.addCoverageReason(ReasonAnchorEvictedReanchored)
}

// considerDiscovered 判断一条新发现记录该丢弃、锁定还是登记为候选。
//
// 求值规则（DESIGN §5.2–5.3）：
//   - 未终态：把响应侧字段一律当 unavailable 求值。DSL 没有取反，三值求值是单调的（unknown 只会在
//     事实到齐后变成 true/false），所以“先保守求值、拿到事实再求值”不会漏掉本来会命中的记录；
//   - 已终态：记录里的响应侧就是完整事实，直接做完整求值，避免为一条已经读完的记录再发一次请求。
func (o *Observation) considerDiscovered(record RecordResult, now time.Time, events *[]Event, matches *[]match) error {
	if warning, skip := o.tunnelSkip(record.Capture); skip {
		if warning != nil {
			*events = append(*events, Event{Kind: EventWarning, Warning: warning})
		}
		return nil
	}
	terminal := record.Capture.EndedAt != nil
	evaluation, err := o.evaluate(record.Capture, !terminal)
	if err != nil {
		return err
	}
	switch evaluation.Value {
	case filter.TruthFalse:
		o.clearDiagnostics(record.Capture.TrafficID)
		return nil
	case filter.TruthTrue:
		*matches = append(*matches, match{record: record, firstMatchedAt: now, terminalAt: terminalTime(terminal, now)})
		return nil
	default:
	}
	if err := o.storeDiagnostics(record.Capture.TrafficID, evaluation); err != nil {
		return err
	}
	if !terminal {
		return o.addCandidate(record, now, false)
	}
	// 终态仍 unknown：正文可能晚到时先给 R30 的有界重读窗口；否则保留诊断事实后退休
	// （不算“证明不匹配”）。
	if o.bodyWaitable(record) {
		return o.addCandidate(record, now, true)
	}
	return nil
}

// applyRefresh 处理一次轻量存活核对。
//
// 只有调用方显式说 Present=false 才算消失：结果里没提到的 ID 不能当成被淘汰（漏填结果不等于证据）。
func (o *Observation) applyRefresh(result ReadResult, now time.Time) error {
	if len(result.Request.IDs) > 0 {
		o.lastRefreshAt = now
	}
	for _, live := range result.Liveness {
		item, ok := o.entries[live.ID]
		if !ok {
			continue
		}
		if !live.Present {
			if err := o.handleMissing(item, now); err != nil {
				return err
			}
			continue
		}
		switch item.role {
		case roleCandidate:
			o.candidateRotation++
			item.nextCheckAt = now.Add(o.limits.CandidateCheckInterval)
			if live.Ended && !item.terminalSeen {
				// 终态提示不等于最终结果（DESIGN §5.4）：先排一次完整读取，再求值/交付。
				item.terminalSeen = true
				item.terminalSeenAt = now
				item.readDue = true
			}
		case roleTarget:
			if live.Ended && !item.terminalSeen {
				item.terminalSeen = true
				item.terminalSeenAt = now
				item.readDue = true
			}
		}
	}
	return nil
}

// applyFullRead 处理一次按 ID 的完整读取（候选核对、目标交付读取、正文重读）。
func (o *Observation) applyFullRead(result ReadResult, now time.Time, events *[]Event, matches *[]match) error {
	for _, id := range result.Request.IDs {
		item, ok := o.entries[id]
		if !ok {
			// 已退休（例如槽满后退休的候选）：它的生命周期不再影响本次观察。
			continue
		}
		record, ok := result.Records[id]
		if !ok {
			if err := o.handleMissing(item, now); err != nil {
				return err
			}
			continue
		}
		item.readDue = false
		item.bodyRetryAt = time.Time{}
		if record.Capture.EndedAt != nil {
			item.terminalRead = true
		}
		switch item.role {
		case roleTarget:
			if !item.terminalSeen {
				item.terminalSeen = true
				item.terminalSeenAt = now
			}
			if err := o.finalize(item, record, now, events); err != nil {
				return err
			}
		case roleCandidate:
			if err := o.considerCandidateRead(item, record, now, matches); err != nil {
				return err
			}
		}
	}
	return nil
}

// considerCandidateRead 用一次完整读取重新求值候选。
//
// 候选终态已读且明确不匹配 → 退休；终态仍 unknown → 正文可能晚到时先重读，否则保留诊断事实后退休；
// 仍未终态 → 5 s 后再核对。
func (o *Observation) considerCandidateRead(item *entry, record RecordResult, now time.Time, matches *[]match) error {
	evaluation, err := o.evaluate(record.Capture, false)
	if err != nil {
		return err
	}
	if err := o.storeDiagnostics(item.id, evaluation); err != nil {
		return err
	}
	switch evaluation.Value {
	case filter.TruthTrue:
		terminal := record.Capture.EndedAt != nil
		*matches = append(*matches, match{record: record, firstMatchedAt: now, terminalAt: terminalTime(terminal, now)})
		o.retire(item)
		return nil
	case filter.TruthFalse:
		o.retire(item)
		return nil
	default:
	}
	if record.Capture.EndedAt == nil {
		// 终态提示与完整读取不一致：以完整读取为准，把候选留在“未终态”，下次核对再判。
		item.terminalSeen = false
		item.nextCheckAt = now.Add(o.limits.CandidateCheckInterval)
		return nil
	}
	if item.terminalSeenAt.IsZero() {
		item.terminalSeenAt = now
	}
	item.terminalSeen = true
	if o.bodyWaitable(record) && now.Before(item.terminalSeenAt.Add(o.limits.BodyRetryWindow)) {
		item.bodyRetryAt = now.Add(o.limits.BodyRetryInterval)
		return nil
	}
	o.retire(item)
	return nil
}

// finalize 用一条终态完整记录做最终求值，然后交付或在正文窗口内继续重读。
//
// R30：Whistle 先写 endTime 再异步写解压后的正文，因此“终态提示”不等于“正文可见”。窗口内每
// BodyRetryInterval 重读一次（最多 BodyRetryWindow），等待计入 timeout；超窗照常交付并标
// incomplete + body-missing。
func (o *Observation) finalize(item *entry, record RecordResult, now time.Time, events *[]Event) error {
	evaluation, err := o.evaluate(record.Capture, false)
	if err != nil {
		return err
	}
	item.finalResult = evaluation.Value
	if err := o.storeDiagnostics(item.id, evaluation); err != nil {
		return err
	}
	if item.terminalSeenAt.IsZero() {
		item.terminalSeenAt = now
	}
	if o.needsMoreFacts(record) && now.Before(item.terminalSeenAt.Add(o.limits.BodyRetryWindow)) {
		item.bodyRetryAt = now.Add(o.limits.BodyRetryInterval)
		return nil
	}
	o.deliver(item, record, now, events)
	return nil
}

// selectMatches 按本轮新得到 true 的记录填槽。
//
// 保留旧批内选择顺序：startedAt DESC，时间相同按 ID 词法降序 tie-break；逐轮填充剩余槽位，先到
// 先得，后续较新的请求不替换已锁目标。槽满后停止发现并退休未选候选（DESIGN §5.2），不再让无关
// 候选的后续生命周期打断已锁定的目标。
func (o *Observation) selectMatches(matches []match, now time.Time, events *[]Event) error {
	sort.SliceStable(matches, func(i, j int) bool {
		left, right := matches[i].record.Capture, matches[j].record.Capture
		if left.StartedAt != right.StartedAt {
			return left.StartedAt > right.StartedAt
		}
		return left.TrafficID > right.TrafficID
	})
	for _, candidate := range matches {
		if o.selected >= o.count {
			break
		}
		id := candidate.record.Capture.TrafficID
		if _, ok := o.entries[id]; ok {
			continue
		}
		if err := o.ensureCapacity(id); err != nil {
			return err
		}
		item := &entry{
			id:             id,
			role:           roleTarget,
			firstSeenAt:    now,
			firstMatchedAt: candidate.firstMatchedAt,
			selectionIndex: o.selected,
		}
		o.entries[id] = item
		o.selected++
		o.stats.SelectedTargets++
		if candidate.terminalAt.IsZero() {
			// 未终态：等存活核对报告 endTime 后再做完整读取。
			continue
		}
		item.terminalSeen = true
		item.terminalRead = true
		item.terminalSeenAt = candidate.terminalAt
		if err := o.finalize(item, candidate.record, now, events); err != nil {
			return err
		}
	}
	if o.selected >= o.count {
		o.retireCandidates()
	}
	return nil
}

// deliver 交付一条终态 item 并释放正文。
//
// 交付后本包不再引用这条 capture：item 由调用方写走后即可回收，不形成第二份正文缓存。
func (o *Observation) deliver(item *entry, record RecordResult, now time.Time, events *[]Event) {
	completeness := record.Capture.Completeness
	if o.bodyWaitable(record) {
		// 窗口已过而正文仍然缺失：照常交付，并把“正文缺失”写进这条 item 的完整性。
		completeness = completeness.Add(capture.ReasonBodyMissing)
	}
	record.Capture.Completeness = completeness
	*events = append(*events, Event{
		Kind: EventItem,
		Item: &Item{
			Capture: record.Capture,
			Observation: ItemObservation{
				SelectionIndex:    item.selectionIndex,
				FirstMatchedAt:    session.FormatTimestamp(item.firstMatchedAt),
				SelectedByFilter:  true,
				FinalFilterResult: item.finalResult,
			},
		},
	})
	o.mergeCompleteness(completeness)
	item.role = roleDelivered
	item.bodyRetryAt = time.Time{}
	item.readDue = false
	o.delivered++
	o.stats.DeliveredTargets++
}

// handleMissing 处理一条被调用方确认不在缓存里的记录。
func (o *Observation) handleMissing(item *entry, now time.Time) error {
	switch item.role {
	case roleDelivered:
		// 已交付终态后的正常淘汰：只计数并退休，不延长观察寿命（DESIGN §5.6）。
		o.stats.EvictedAfterTerminal++
		o.retire(item)
		return nil
	case roleTarget:
		// 终态提示与完整读取之间目标被淘汰同样是 TRAFFIC_TARGET_LOST（DESIGN §5.3）。
		o.stats.TargetMissingBeforeTerminal++
		o.retire(item)
		return targetLostError(item.id)
	default:
		if item.terminalRead {
			// 完整终态已读（求值仍 unknown）：之后的淘汰只退休；仅有终态提示仍算证据丢失。
			o.retire(item)
			return nil
		}
		o.stats.CandidateMissingBeforeTerminal++
		o.retire(item)
		return candidateLostError(item.id)
	}
}

// fail 结束观察并返回唯一的失败事件。
func (o *Observation) fail(err error, events []Event) []Event {
	o.failure = protocol.FromError(err)
	o.finished = true
	return append(events, Event{Kind: EventFailure, Failure: o.failure})
}

// addCandidate 登记一条候选（未终态，或终态但正文可能晚到）。
func (o *Observation) addCandidate(record RecordResult, now time.Time, terminal bool) error {
	id := record.Capture.TrafficID
	if _, ok := o.entries[id]; ok {
		return nil
	}
	if err := o.ensureCapacity(id); err != nil {
		return err
	}
	item := &entry{
		id:          id,
		role:        roleCandidate,
		firstSeenAt: now,
		nextCheckAt: now.Add(o.limits.CandidateCheckInterval),
	}
	if terminal {
		// 发现页已带完整终态记录，无需再读一遍才能确认终态事实。
		item.terminalSeen = true
		item.terminalRead = true
		item.terminalSeenAt = now
		item.bodyRetryAt = now.Add(o.limits.BodyRetryInterval)
	}
	o.entries[id] = item
	return nil
}

// retireCandidates 在槽满后退休所有未选候选。
func (o *Observation) retireCandidates() {
	for _, item := range o.entries {
		if item.role == roleCandidate {
			o.retire(item)
		}
	}
}

// retire 停止跟踪一条记录。
//
// 诊断事实（o.diagnostics）保留：退休不等于“证明不匹配”，unknown 计数仍要进 summary。
func (o *Observation) retire(item *entry) {
	if item == nil {
		return
	}
	delete(o.entries, item.id)
}

// knownID 报告一个 ID 是否已经在跟踪中（候选、目标或已交付）。
func (o *Observation) knownID(id string) bool {
	_, ok := o.entries[id]
	return ok
}

// noteSeen 记录一条见过的 ID 及其终态事实（最新在前、按 ID 去重）。
//
// 用途只有一个：R31 重新锚定时挑一个“自己见过、可能仍在缓存”的 ID，并用最新那条的 endTime 判断
// 它被删能不能由老化解释。不能依赖 ID 字典序（契约 §15.5：序号不补零，字典序不能当连续性证据）。
//
// hasFact=false 表示只有 ID、没有记录事实（例如准备阶段固定的起点 endId）；这种条目不能用来判断
// 老化。重复见到同一条 ID 时只刷新事实、不改变位置：位置表达“最新”的先后顺序，重放旧记录不能把
// 它推到前面。列表长度受 MaxRecentIDs 约束，新增的事实不会突破既有的容量预算。
func (o *Observation) noteSeen(id string, hasFact bool, endedAt time.Time) {
	if id == "" {
		return
	}
	for i := range o.recentIDs {
		if o.recentIDs[i].id != id {
			continue
		}
		if hasFact {
			o.recentIDs[i].fact = true
			o.recentIDs[i].endedAt = endedAt
		}
		return
	}
	o.recentIDs = append([]recentID{{id: id, fact: hasFact, endedAt: endedAt}}, o.recentIDs...)
	if len(o.recentIDs) > o.limits.MaxRecentIDs {
		o.recentIDs = o.recentIDs[:o.limits.MaxRecentIDs]
	}
}

// parseEndedAt 解析规范化记录的 endTime；缺失或无法解析时返回零值（按“仍在途”处理）。
func parseEndedAt(endedAt *string) time.Time {
	if endedAt == nil {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, *endedAt)
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

// latestSeenRecord 返回最新见过的那条 seen ID 及其记录事实。
//
// ok=false 表示最新的那条只有 ID、没有记录事实（规范化失败等）：不能证明它的消失是老化，调用方按
// 前缀截断处理。这里刻意只看最新那条：更旧的记录被老化删掉不能解释更新记录的去向。
func (o *Observation) latestSeenRecord() (recentID, bool) {
	if len(o.recentIDs) == 0 {
		return recentID{}, false
	}
	latest := o.recentIDs[0]
	return latest, latest.fact
}

// beforeBoundary 判断一条发现记录是否在观察起点（ready）之前就已存在。
//
// `traffic wait` 只看 ready 之后的新请求（R35）：正常续读不会看到起点之前的记录（游标从 ready 时的
// endId 开始），只有 R31 从保留窗口开头续读才会翻到它们。startTime 无法解析时按“不是旧记录”处理
// （规范化已经要求它是 canonical 时间戳）。
func (o *Observation) beforeBoundary(record capture.Capture) bool {
	if record.StartedAt == "" {
		return false
	}
	started, err := time.Parse(time.RFC3339Nano, record.StartedAt)
	if err != nil {
		return false
	}
	return started.Before(o.readyAt)
}

// addCoverageReason 追加一个观察侧 coverage reason code（去重、固定顺序）。
func (o *Observation) addCoverageReason(code string) {
	for _, existing := range o.coverageReasons {
		if existing == code {
			return
		}
	}
	o.coverageReasons = append(o.coverageReasons, code)
}

// terminalTime 把“是否已终态”折成 match.terminalAt。
func terminalTime(terminal bool, now time.Time) time.Time {
	if !terminal {
		return time.Time{}
	}
	return now
}
