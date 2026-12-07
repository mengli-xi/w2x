package observe

import (
	"reflect"
	"testing"
	"time"
)

// TestCandidateLostFails 覆盖候选未终态就消失。
func TestCandidateLostFails(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) { o.Timeout = 10 * time.Second })
	h.discoveryRound(true, []string{"C"}, pendingRecord("C", testReadyAt))
	h.advance(5 * time.Second)
	events := h.refreshRound(Liveness{ID: "C", Present: false})
	failure := failureOf(t, events)
	if failure.Code != CodeCandidateLost {
		t.Fatalf("failure code = %q, want %q", failure.Code, CodeCandidateLost)
	}
	if failure.Details["trafficId"] != "C" {
		t.Fatalf("failure details = %+v, want trafficId C", failure.Details)
	}
	if h.obs.stats.CandidateMissingBeforeTerminal != 1 {
		t.Fatalf("stats = %+v, want one candidate loss", h.obs.Snapshot().Stats)
	}
	snapshot := h.obs.Snapshot()
	if snapshot.PendingCandidateCount != 0 {
		t.Fatalf("pending candidates = %d, want 0", snapshot.PendingCandidateCount)
	}
	if snapshot.Stats.CandidateMissingBeforeTerminal != 1 {
		t.Fatalf("snapshot stats = %+v, want one candidate loss", snapshot.Stats)
	}
	if source, ok := h.obs.Source(); !ok || source.Kind != "whistle-cache" {
		t.Fatalf("source = %+v ok = %v, want the caller DTO", source, ok)
	}
	if plan := h.plan(); !plan.Done || len(plan.Requests) != 0 {
		t.Fatalf("plan after failure = %+v, want done", plan)
	}
}

// TestCandidateLostAfterTerminalHintFails 覆盖终态提示后、完整读取前被淘汰：提示不能替代求值事实。
func TestCandidateLostAfterTerminalHintFails(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) { o.Timeout = 10 * time.Second })
	h.discoveryRound(true, []string{"C"}, pendingRecord("C", testReadyAt))
	h.advance(CandidateCheckInterval)
	h.refreshRound(Liveness{ID: "C", Present: true, Ended: true})
	read := h.requireRead(ReadVerify)
	if !reflect.DeepEqual(read.IDs, []string{"C"}) {
		t.Fatalf("verify ids = %v, want [C]", read.IDs)
	}
	events := h.apply(Round{Results: []ReadResult{{Request: read}}})
	failure := failureOf(t, events)
	if failure.Code != CodeCandidateLost || failure.Details["trafficId"] != "C" {
		t.Fatalf("failure = %+v, want candidate C lost", failure)
	}
	if snapshot := h.obs.Snapshot(); snapshot.Stats.CandidateMissingBeforeTerminal != 1 || snapshot.PendingCandidateCount != 0 {
		t.Fatalf("snapshot = %+v, want one retired lost candidate", snapshot)
	}
	if !h.plan().Done || len(h.tick(10*time.Second)) != 0 {
		t.Fatal("candidate loss must end the observation without a later timeout")
	}
}

// TestCandidateEvictedAfterFullTerminalReadRetires 覆盖完整终态已读但正文仍 unknown 时的正常退休。
func TestCandidateEvictedAfterFullTerminalReadRetires(t *testing.T) {
	for _, discoveredTerminal := range []bool{false, true} {
		name := "verified"
		if discoveredTerminal {
			name = "discovered"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "resB:ok", func(o *Options) { o.Timeout = 10 * time.Second })
			record := terminalMissingBodyRecord("C", testReadyAt, 200)
			if discoveredTerminal {
				h.discoveryRound(true, []string{"C"}, record)
			} else {
				h.discoveryRound(true, []string{"C"}, pendingRecord("C", testReadyAt))
				h.advance(CandidateCheckInterval)
				h.refreshRound(Liveness{ID: "C", Present: true, Ended: true})
				read := h.requireRead(ReadVerify)
				h.apply(Round{Results: []ReadResult{{Request: read, Records: map[string]RecordResult{"C": record}}}})
			}
			h.advance(BodyRetryInterval)
			retry := h.requireRead(ReadBodyRetry)
			events := h.apply(Round{Results: []ReadResult{{Request: retry}}})
			if failure := findFailure(events); failure != nil {
				t.Fatalf("unexpected failure after full terminal read: %+v", failure)
			}
			if h.obs.Snapshot().PendingCandidateCount != 0 || h.obs.Snapshot().Stats.CandidateMissingBeforeTerminal != 0 {
				t.Fatalf("snapshot = %+v, want normal retirement", h.obs.Snapshot())
			}
			if _, ok := h.obs.diagnostics["C"]; !ok {
				t.Fatal("retirement must keep the unknown diagnostic fact")
			}
			summary := summaryOf(t, h.tick(10*time.Second))
			if summary.Reason != SummaryTimeout || summary.FilterDiagnostics.UnknownCount != 1 {
				t.Fatalf("summary = %+v, want timeout with the unknown fact", summary)
			}
		})
	}
}

// TestCandidateFullReadRetryKeepsPendingEvidence 覆盖传输失败未提交读取结果时，完整读取仍待办。
//
// 可重试的传输失败只推进时间，不喂 Round.Err；最终失败才由 Apply 结束观察。
func TestCandidateFullReadRetryKeepsPendingEvidence(t *testing.T) {
	h := newHarness(t, "s:200")
	h.discoveryRound(true, []string{"C"}, pendingRecord("C", testReadyAt))
	h.advance(CandidateCheckInterval)
	h.refreshRound(Liveness{ID: "C", Present: true, Ended: true})
	read := h.requireRead(ReadVerify)
	if events := h.tick(250 * time.Millisecond); len(events) != 0 {
		t.Fatalf("events = %+v, want no result during transport retry", events)
	}
	if retry := h.requireRead(ReadVerify); !reflect.DeepEqual(retry, read) {
		t.Fatalf("retry = %+v, want the same full read %+v", retry, read)
	}
	// 重读成功却未带 endTime：仍没有终态完整事实，下次核对不能静默丢弃。
	h.apply(Round{Results: []ReadResult{{Request: read, Records: map[string]RecordResult{"C": pendingRecord("C", testReadyAt)}}}})
	h.requireNoRead(ReadVerify)
	h.advance(CandidateCheckInterval)
	events := h.refreshRound(Liveness{ID: "C", Present: false})
	if failure := failureOf(t, events); failure.Code != CodeCandidateLost {
		t.Fatalf("failure = %+v, want candidate lost after nonterminal read", failure)
	}
}

// TestTargetLostFails 覆盖锁定目标交付前消失。
func TestTargetLostFails(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.discoveryRound(true, []string{"A"}, pendingRecord("A", testReadyAt))
	events := h.refreshRound(Liveness{ID: "A", Present: false})
	failure := failureOf(t, events)
	if failure.Code != CodeTargetLost {
		t.Fatalf("failure code = %q, want %q", failure.Code, CodeTargetLost)
	}
	if h.obs.stats.TargetMissingBeforeTerminal != 1 {
		t.Fatalf("stats = %+v, want one target loss", h.obs.Snapshot().Stats)
	}
}

// TestTargetLostAfterTerminalFails 覆盖“终态提示与完整读取之间被淘汰”。
func TestTargetLostAfterTerminalFails(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	events := h.readRoundMissing(ReadFull, "A")
	failure := failureOf(t, events)
	if failure.Code != CodeTargetLost {
		t.Fatalf("failure code = %q, want %q", failure.Code, CodeTargetLost)
	}
}

// TestCandidateTerminalEvictionIsNotAnError 覆盖“候选已读到终态，之后老化只退休”。
func TestCandidateTerminalEvictionIsNotAnError(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) { o.Timeout = 10 * time.Second })
	h.discoveryRound(true, []string{"C"}, pendingRecord("C", testReadyAt))
	// 候选核对：终态但仍 unknown（SSE 的正文只在 frames 里，永远等不到）→ 保留诊断后退休。
	h.readRound(ReadVerify, terminalUnknownRecord("C", testReadyAt))
	if _, ok := h.obs.entries["C"]; ok {
		t.Fatal("terminal unknown candidate must be retired")
	}
	if _, ok := h.obs.diagnostics["C"]; !ok {
		t.Fatal("terminal unknown candidate must keep its diagnostic fact")
	}
}

// TestEvictedAfterTerminalOnlyCounts 覆盖交付后淘汰只计数。
func TestEvictedAfterTerminalOnlyCounts(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) { o.Count = 2 })
	h.discoveryRound(true, []string{"A", "B"},
		pendingRecord("A", testReadyAt.Add(time.Second)),
		pendingRecord("B", testReadyAt),
	)
	if items := itemsOf(h.readRound(ReadFull, terminalRecord("A", testReadyAt.Add(time.Second), 200, "a"))); len(items) != 1 {
		t.Fatalf("items = %+v, want A delivered", items)
	}
	events := h.refreshRound(
		Liveness{ID: "A", Present: false},
		Liveness{ID: "B", Present: true},
	)
	if failure := findFailure(events); failure != nil {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	if h.obs.stats.EvictedAfterTerminal != 1 {
		t.Fatalf("evictedAfterTerminal = %d, want 1", h.obs.stats.EvictedAfterTerminal)
	}
	if len(h.obs.Snapshot().PendingTargetIDs) != 1 {
		t.Fatalf("pending targets = %v, want B still pending", h.obs.Snapshot().PendingTargetIDs)
	}
}

// TestCapacityExceededFailsExplicitly 覆盖观察预算：不能静默丢候选。
func TestCapacityExceededFailsExplicitly(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) {
		o.Count = 5
		o.Limits = Limits{MaxTrackedIDs: 2}
	})
	events := h.discoveryRound(true, []string{"C1", "C2", "C3"},
		pendingRecord("C1", testReadyAt),
		pendingRecord("C2", testReadyAt.Add(time.Second)),
		pendingRecord("C3", testReadyAt.Add(2*time.Second)),
	)
	failure := failureOf(t, events)
	if failure.Code != CodeCapacityExceeded {
		t.Fatalf("failure code = %q, want %q", failure.Code, CodeCapacityExceeded)
	}
	if failure.Details["maximumTrackedIds"] != 2 {
		t.Fatalf("failure details = %+v", failure.Details)
	}
	if h.obs.trackedIDCount() > 2 {
		t.Fatalf("tracked ids = %d, must stay within budget", h.obs.trackedIDCount())
	}
}

// TestCandidateCheckCadenceAndRotation 覆盖候选每 5 s 核对一次、单批 ≤ MaxReadBatch 与轮转。
func TestCandidateCheckCadenceAndRotation(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) {
		o.Count = 6
		o.Limits = Limits{MaxReadBatch: 2}
	})
	records := []RecordResult{
		pendingRecord("C1", testReadyAt),
		pendingRecord("C2", testReadyAt.Add(time.Second)),
		pendingRecord("C3", testReadyAt.Add(2*time.Second)),
		pendingRecord("C4", testReadyAt.Add(3*time.Second)),
		pendingRecord("C5", testReadyAt.Add(4*time.Second)),
	}
	h.discoveryRound(true, []string{"C1", "C2", "C3", "C4", "C5"}, records...)

	// 5 s 之前不核对候选。
	h.advance(time.Second)
	if requests := grepRequests(h.plan(), ReadRefresh); len(requests) != 0 {
		t.Fatalf("candidate refresh too early: %+v", requests)
	}
	h.advance(4 * time.Second)
	requests := grepRequests(h.plan(), ReadRefresh)
	if countIDs(requests) != 5 {
		t.Fatalf("refresh ids = %d, want 5", countIDs(requests))
	}
	for _, request := range requests {
		if len(request.IDs) > 2 {
			t.Fatalf("batch size = %d, want <= 2", len(request.IDs))
		}
	}
	if !reflect.DeepEqual(requests[0].IDs, []string{"C1", "C2"}) {
		t.Fatalf("first batch = %v, want [C1 C2]", requests[0].IDs)
	}
	h.refreshRound(
		Liveness{ID: "C1", Present: true},
		Liveness{ID: "C2", Present: true},
		Liveness{ID: "C3", Present: true},
		Liveness{ID: "C4", Present: true},
		Liveness{ID: "C5", Present: true},
	)
	// C1 核对后明确不匹配（终态 404）：退休，到期集合缩到 4 个，轮转起点因此可见。
	h.readRound(ReadVerify, terminalRecord("C1", testReadyAt, 404, "nope"))
	h.advance(5 * time.Second)
	requests = grepRequests(h.plan(), ReadRefresh)
	if countIDs(requests) != 4 {
		t.Fatalf("refresh ids = %d, want 4", countIDs(requests))
	}
	if !reflect.DeepEqual(requests[0].IDs, []string{"C3", "C4"}) {
		t.Fatalf("rotated first batch = %v, want [C3 C4]", requests[0].IDs)
	}
}

// TestFilterDiagnosticsDeduplicatedByID 覆盖 filterDiagnostics 按 trafficId 去重。
func TestFilterDiagnosticsDeduplicatedByID(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) {
		o.Count = 2
		o.Timeout = 10 * time.Second
	})
	h.discoveryRound(true, []string{"C"}, pendingRecord("C", testReadyAt))
	// 同一请求多轮求值仍只算一个 unknown。
	h.readRound(ReadVerify, pendingRecord("C", testReadyAt))
	h.readRound(ReadVerify, pendingRecord("C", testReadyAt))
	h.readRound(ReadVerify, pendingRecord("C", testReadyAt))
	summary := summaryOf(t, h.tick(10*time.Second))
	if summary.FilterDiagnostics.UnknownCount != 1 {
		t.Fatalf("unknownCount = %d, want 1", summary.FilterDiagnostics.UnknownCount)
	}
	if summary.FilterDiagnostics.UnknownByField["status"] != 1 {
		t.Fatalf("unknownByField = %+v, want status=1", summary.FilterDiagnostics.UnknownByField)
	}
	if h.obs.stats.Polls != 0 {
		t.Fatalf("polls = %d, want 0 (stats come from the caller)", h.obs.stats.Polls)
	}
}
