package observe

import (
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/source"
)

// testReadyAt 是全部用例的 ready 时刻（固定的 UTC 基准，测试不依赖真实时钟）。
var testReadyAt = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

// harness 把一次观察包装成“当前时刻 + 状态机”，测试只需描述每一轮读到什么。
type harness struct {
	t   *testing.T
	obs *Observation
	at  time.Time
	// anchorTime 非 nil 时，带锚点且锚点在缓存里的发现结果带上这份锚点时间事实（模拟 composerTime）。
	anchorTime *AnchorTime
}

// anchorEndedAt 构造“锚点已终态”的时间事实。
func anchorEndedAt(at time.Time) *AnchorTime {
	copied := at
	return &AnchorTime{EndedAt: &copied}
}

// newHarness 用真实分过滤器与默认预算构造状态机。
//
// 默认用空缓存起点（boundaryKind=empty），需要固定 endId 起点的用例自己覆盖 Boundary。
func newHarness(t *testing.T, expression string, mutate ...func(*Options)) *harness {
	t.Helper()
	compiled, err := filter.Compile(expression, filter.Options{})
	if err != nil {
		t.Fatalf("filter.Compile(%q) error = %v", expression, err)
	}
	options := Options{
		Filter:       compiled,
		Count:        1,
		Timeout:      30 * time.Second,
		ReadyAt:      testReadyAt,
		Boundary:     Boundary{Kind: BoundaryEmpty},
		ReqCacheSize: 3000,
	}
	for _, apply := range mutate {
		apply(&options)
	}
	observation, err := New(options)
	if err != nil {
		t.Fatalf("New(%+v) error = %v", options, err)
	}
	return &harness{t: t, obs: observation, at: testReadyAt}
}

// plan 返回当前时刻的 Plan。
func (h *harness) plan() Plan { return h.obs.Plan(h.at) }

// advance 推进测试时钟。
func (h *harness) advance(duration time.Duration) { h.at = h.at.Add(duration) }

// apply 在当前时刻应用一轮结果。
func (h *harness) apply(round Round) []Event {
	h.t.Helper()
	if round.Source.Kind == "" {
		round.Source = testSource()
	}
	events := h.obs.Apply(round, h.at)
	return events
}

// tick 推进时钟并用空轮应用一次（纯时间推进）。
func (h *harness) tick(duration time.Duration) []Event {
	h.advance(duration)
	return h.apply(Round{})
}

// requireRead 断言当前 Plan 里存在某类请求并返回它。
func (h *harness) requireRead(kind ReadKind) Read {
	h.t.Helper()
	plan := h.plan()
	for _, request := range plan.Requests {
		if request.Kind == kind {
			return request
		}
	}
	h.t.Fatalf("plan has no %q request: %+v (wait=%s)", kind, plan.Requests, plan.Wait)
	return Read{}
}

// requireNoRead 断言当前 Plan 里没有某类请求。
func (h *harness) requireNoRead(kind ReadKind) {
	h.t.Helper()
	for _, request := range h.plan().Requests {
		if request.Kind == kind {
			h.t.Fatalf("plan must not contain %q request: %+v", kind, request)
		}
	}
}

// discoveryRound 用当前 Plan 的发现请求跑一轮发现。
//
// records 是能规范化的记录；ids 是发现响应的 newIds（可能包含不可用记录），LastID 取最后一个。
func (h *harness) discoveryRound(anchorPresent bool, ids []string, records ...RecordResult) []Event {
	h.t.Helper()
	read := h.requireRead(ReadDiscovery)
	result := ReadResult{Request: read, NewIDs: ids, AnchorPresent: anchorPresent, Records: map[string]RecordResult{}}
	if anchorPresent && h.anchorTime != nil {
		result.AnchorTime = h.anchorTime
	}
	for _, record := range records {
		result.Records[record.Capture.TrafficID] = record
	}
	if len(ids) > 0 {
		result.LastID = ids[len(ids)-1]
	}
	return h.apply(Round{Results: []ReadResult{result}})
}

// refreshRound 用当前 Plan 的全部存活核对请求跑一轮。
//
// 每个批次只填它自己问到的 ID：批量大小是真实分片，不能把同一份结果重复塞给每个批次。
func (h *harness) refreshRound(liveness ...Liveness) []Event {
	h.t.Helper()
	byID := make(map[string]Liveness, len(liveness))
	for _, live := range liveness {
		byID[live.ID] = live
	}
	plan := h.plan()
	results := make([]ReadResult, 0, len(plan.Requests))
	for _, request := range plan.Requests {
		if request.Kind != ReadRefresh {
			continue
		}
		result := ReadResult{Request: request}
		for _, id := range request.IDs {
			if live, ok := byID[id]; ok {
				result.Liveness = append(result.Liveness, live)
			}
		}
		results = append(results, result)
	}
	if len(results) == 0 {
		h.t.Fatalf("plan has no refresh request: %+v (wait=%s)", plan.Requests, plan.Wait)
	}
	return h.apply(Round{Results: results})
}

// anchorProbeRound 用当前 Plan 的锚点存在性核对请求跑一轮（R31）。
//
// 结果按请求里的 ID 顺序填回：状态机按“最新优先”的顺序挑第一条仍然存在的 ID。
func (h *harness) anchorProbeRound(present map[string]bool) []Event {
	h.t.Helper()
	read := h.requireRead(ReadAnchorProbe)
	result := ReadResult{Request: read}
	for _, id := range read.IDs {
		result.Liveness = append(result.Liveness, Liveness{ID: id, Present: present[id]})
	}
	return h.apply(Round{Results: []ReadResult{result}})
}

// nextDiscoveryRound 先空闲一个周期再跑发现（发现入口不是每轮都有）。
func (h *harness) nextDiscoveryRound(anchorPresent bool, ids []string, records ...RecordResult) []Event {
	h.t.Helper()
	h.advance(IdlePollInterval)
	return h.discoveryRound(anchorPresent, ids, records...)
}

// readRound 直接喂一次按 ID 的完整读取结果（不经过 Plan）。
//
// 允许绕过 Plan 是因为 Apply 只看 ReadResult.Request；这样“交付顺序与锁定顺序不同”这类用例不必先
// 构造出完整的 5 s 时序。
func (h *harness) readRound(kind ReadKind, records ...RecordResult) []Event {
	h.t.Helper()
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.Capture.TrafficID)
	}
	result := ReadResult{Request: Read{Kind: kind, IDs: ids}, Records: map[string]RecordResult{}}
	for _, record := range records {
		result.Records[record.Capture.TrafficID] = record
	}
	return h.apply(Round{Results: []ReadResult{result}})
}

// readRoundMissing 喂一次“要读的 ID 全都不在缓存里”的完整读取结果。
func (h *harness) readRoundMissing(kind ReadKind, ids ...string) []Event {
	h.t.Helper()
	result := ReadResult{Request: Read{Kind: kind, IDs: ids}, Records: map[string]RecordResult{}}
	return h.apply(Round{Results: []ReadResult{result}})
}

// itemsOf 取出事件里的交付 item。
func itemsOf(events []Event) []*Item {
	items := make([]*Item, 0, len(events))
	for _, event := range events {
		if event.Kind == EventItem && event.Item != nil {
			items = append(items, event.Item)
		}
	}
	return items
}

// firstItem 返回第一个交付 item（没有时返回 nil）。
func firstItem(events []Event) *Item {
	for _, event := range events {
		if event.Kind == EventItem && event.Item != nil {
			return event.Item
		}
	}
	return nil
}

// summaryOf 取出唯一的 summary 事件。
func summaryOf(t *testing.T, events []Event) *Summary {
	t.Helper()
	for _, event := range events {
		if event.Kind == EventSummary {
			if event.Summary == nil {
				t.Fatal("summary event without summary")
			}
			return event.Summary
		}
	}
	t.Fatalf("no summary event in %+v", events)
	return nil
}

// failureOf 取出唯一的 failure 事件。
func failureOf(t *testing.T, events []Event) *protocol.Error {
	t.Helper()
	for _, event := range events {
		if event.Kind == EventFailure {
			if event.Failure == nil {
				t.Fatal("failure event without error")
			}
			return event.Failure
		}
	}
	t.Fatalf("no failure event in %+v", events)
	return nil
}

// warningsOf 取出事件里的 warning。
func warningsOf(events []Event) []protocol.Warning {
	warnings := make([]protocol.Warning, 0, len(events))
	for _, event := range events {
		if event.Kind == EventWarning && event.Warning != nil {
			warnings = append(warnings, *event.Warning)
		}
	}
	return warnings
}

// testSource 是调用方喂入的 source DTO（观察层只透传）。
func testSource() source.Source {
	return source.Source{
		Kind:          source.KindWhistleCache,
		SessionID:     "0f0b7c1e-0000-4000-8000-000000000001",
		SourceEpoch:   "incarnation-1",
		ReadStartedAt: session.FormatTimestamp(testReadyAt),
		ReadEndedAt:   session.FormatTimestamp(testReadyAt),
		Coverage: source.Coverage{
			Scope:       source.ScopeRetainedCache,
			Continuity:  source.ContinuityUnknown,
			ReasonCodes: []string{source.ReasonNoEvictionLedger},
		},
	}
}

// pendingRecord 构造一条仍在进行、请求侧完整的记录。
func pendingRecord(id string, started time.Time) RecordResult {
	url := "https://api.example.com/" + id
	domain := "api.example.com"
	method := "GET"
	zero := 0
	return RecordResult{Capture: capture.Capture{
		TrafficID: id,
		URL:       &url,
		Domain:    &domain,
		Method:    &method,
		StartedAt: session.FormatTimestamp(started),
		State:     capture.StateInFlight,
		Request: capture.Message{
			Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
				{Name: "host", OriginalName: "Host", Value: "api.example.com"},
			}},
			Body: capture.Body{State: capture.BodyEmpty, Payload: &capture.BodyPayload{Bytes: []byte{}, UTF8: true}, TotalBytes: &zero},
		},
		Completeness: capture.FreezeCompleteness(false, nil),
	}}
}

// terminalRecord 构造一条已终态、响应侧完整的记录。
func terminalRecord(id string, started time.Time, status int, body string) RecordResult {
	record := pendingRecord(id, started)
	ended := session.FormatTimestamp(started.Add(100 * time.Millisecond))
	total := len(body)
	record.Capture.EndedAt = &ended
	record.Capture.Status = &status
	record.Capture.State = capture.StateComplete
	record.Capture.Response = &capture.Message{
		Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
			{Name: "content-type", OriginalName: "Content-Type", Value: "text/plain"},
		}},
		Body: capture.Body{State: capture.BodyAvailable, Payload: &capture.BodyPayload{Bytes: []byte(body), UTF8: true}, StoredBytes: total, TotalBytes: &total},
	}
	record.Capture.Completeness = capture.FreezeCompleteness(true, nil)
	return record
}

// terminalMissingBodyRecord 构造一条已终态、但响应正文尚未写入的记录（gzip 异步解压窗口）。
func terminalMissingBodyRecord(id string, started time.Time, status int) RecordResult {
	record := pendingRecord(id, started)
	ended := session.FormatTimestamp(started.Add(100 * time.Millisecond))
	size := 256
	record.Capture.EndedAt = &ended
	record.Capture.Status = &status
	record.Capture.State = capture.StateIncomplete
	record.Capture.Response = &capture.Message{
		Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
			{Name: "content-encoding", OriginalName: "Content-Encoding", Value: "gzip"},
		}},
		Body: capture.Body{State: capture.BodyUnavailable, TotalBytes: &size},
	}
	record.Capture.Completeness = capture.FreezeCompleteness(false, []capture.Reason{capture.ReasonBodyMissing})
	return record
}

// terminalUnknownRecord 构造一条已终态、但过滤所需响应事实仍不可用的记录（契约 §15.10 的 SSE：
// 正文只在 frames 里，res 侧永远没有 base64，因此 resB 条件只能是 unknown）。
func terminalUnknownRecord(id string, started time.Time) RecordResult {
	record := pendingRecord(id, started)
	ended := session.FormatTimestamp(started.Add(100 * time.Millisecond))
	size := 128
	record.Capture.EndedAt = &ended
	record.Capture.State = capture.StateIncomplete
	record.Capture.Response = &capture.Message{
		Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
			{Name: "content-type", OriginalName: "Content-Type", Value: "text/event-stream"},
		}},
		Body: capture.Body{State: capture.BodyUnavailable, TotalBytes: &size},
	}
	record.Capture.Completeness = capture.FreezeCompleteness(false, []capture.Reason{capture.ReasonBodyMissing})
	record.Sse = true
	return record
}

// withBody 给一条“正文缺失”的终态记录补上正文（模拟解压完成后的重读结果）。
func withBody(record RecordResult, body string) RecordResult {
	total := len(body)
	copied := record
	copied.Capture.Response = &capture.Message{
		Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
			{Name: "content-type", OriginalName: "Content-Type", Value: "text/plain"},
		}},
		Body: capture.Body{State: capture.BodyAvailable, Payload: &capture.BodyPayload{Bytes: []byte(body), UTF8: true}, StoredBytes: total, TotalBytes: &total},
	}
	copied.Capture.Completeness = capture.FreezeCompleteness(true, nil)
	copied.Capture.State = capture.StateComplete
	return copied
}

// tunnelRecord 构造一条 CONNECT 记录（captureError 或纯隧道两种形态）。
func tunnelRecord(id, host string, started time.Time, captureError bool) RecordResult {
	url := host + ":443"
	method := "CONNECT"
	record := RecordResult{
		Capture: capture.Capture{
			TrafficID: id,
			URL:       &url,
			Method:    &method,
			StartedAt: session.FormatTimestamp(started),
			Tunnel:    true,
		},
	}
	ended := session.FormatTimestamp(started.Add(10 * time.Millisecond))
	record.Capture.EndedAt = &ended
	if captureError {
		// 契约 §8：captureError 记录的 statusCode 是字符串 sentinel，规范化后是 nil + aborted。
		record.Capture.State = capture.StateAborted
		record.Capture.Completeness = capture.FreezeCompleteness(false, []capture.Reason{capture.ReasonBodyMissing})
	} else {
		status := 200
		record.Capture.Status = &status
		record.Capture.State = capture.StateComplete
		record.Capture.Completeness = capture.FreezeCompleteness(true, nil)
	}
	return record
}

// grepRequests 过滤 Plan 里某一类请求（用于批次断言）。
func grepRequests(plan Plan, kind ReadKind) []Read {
	requests := make([]Read, 0, len(plan.Requests))
	for _, request := range plan.Requests {
		if request.Kind == kind {
			requests = append(requests, request)
		}
	}
	return requests
}

// countIDs 汇总请求里的 ID 数。
func countIDs(requests []Read) int {
	total := 0
	for _, request := range requests {
		total += len(request.IDs)
	}
	return total
}
