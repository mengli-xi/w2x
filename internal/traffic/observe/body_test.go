package observe

import (
	"testing"
	"time"

	"w2x/internal/traffic/capture"
)

// lockTarget 锁一条未终态目标并让它进入“终态提示已读”的状态。
func (h *harness) lockTarget(id string) {
	h.t.Helper()
	h.discoveryRound(true, []string{id}, pendingRecord(id, testReadyAt))
	h.refreshRound(Liveness{ID: id, Present: true, Ended: true})
	full := h.requireRead(ReadFull)
	if len(full.IDs) != 1 || full.IDs[0] != id {
		h.t.Fatalf("full read ids = %v, want [%s]", full.IDs, id)
	}
}

// TestBodyArrivesWithinWindowDeliversComplete 覆盖 R30：正文在窗口内出现时按完整记录交付。
func TestBodyArrivesWithinWindowDeliversComplete(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	missing := terminalMissingBodyRecord("A", testReadyAt, 200)
	events := h.readRound(ReadFull, missing)
	if items := itemsOf(events); len(items) != 0 {
		t.Fatalf("items = %+v, want none while the body may still arrive", items)
	}
	entry := h.obs.entries["A"]
	if entry.bodyRetryAt != testReadyAt.Add(BodyRetryInterval) {
		t.Fatalf("bodyRetryAt = %s, want +%s", entry.bodyRetryAt, BodyRetryInterval)
	}
	// 50 ms 之前不重读。
	h.advance(10 * time.Millisecond)
	if requests := grepRequests(h.plan(), ReadBodyRetry); len(requests) != 0 {
		t.Fatalf("body retry too early: %+v", requests)
	}
	h.advance(40 * time.Millisecond)
	retry := h.requireRead(ReadBodyRetry)
	if len(retry.IDs) != 1 || retry.IDs[0] != "A" {
		t.Fatalf("body retry ids = %v, want [A]", retry.IDs)
	}
	events = h.readRound(ReadBodyRetry, withBody(missing, "hello"))
	items := itemsOf(events)
	if len(items) != 1 {
		t.Fatalf("items = %+v, want one delivery", items)
	}
	if !items[0].Capture.Completeness.Complete || len(items[0].Capture.Completeness.Reasons) != 0 {
		t.Fatalf("completeness = %+v, want complete", items[0].Capture.Completeness)
	}
	if items[0].Capture.Response == nil || string(items[0].Capture.Response.Body.Payload.Bytes) != "hello" {
		t.Fatalf("delivered body = %+v, want hello", items[0].Capture.Response)
	}
	if string(items[0].Observation.FinalFilterResult) != "true" {
		t.Fatalf("finalFilterResult = %q, want true", items[0].Observation.FinalFilterResult)
	}
}

// TestPlanWakesForBodyRetry 覆盖 R30 的调度：正文重读时刻必须参与 Plan.Wait 的计算。
//
// 终态但正文缺失时 bodyRetryAt 在 50 ms 之后。如果 Plan 只把“此刻已到期”的动作算进下一次唤醒，
// 它会返回空闲间隔（500 ms），50 ms 的重读退化成每 500 ms 一次、恰好落在窗口右端：正文晚到
// （契约 §15.4：晚到 p99 37–51 ms、max 54 ms）的 item 会晚约 450 ms 才交付。
func TestPlanWakesForBodyRetry(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	missing := terminalMissingBodyRecord("A", testReadyAt, 200)
	if items := itemsOf(h.readRound(ReadFull, missing)); len(items) != 0 {
		t.Fatalf("items = %+v, want none inside the body window", items)
	}
	// 此刻没有已到期的读取：最后发现与存活核对都还在空闲间隔内。
	if wait := h.plan().Wait; wait != BodyRetryInterval {
		t.Fatalf("plan wait = %s, want %s", wait, BodyRetryInterval)
	}
	// 窗口右端也不会被睡过：把重读间隔推得比窗口还长时，唤醒时刻收敛到窗口截止。
	h.obs.entries["A"].bodyRetryAt = testReadyAt.Add(BodyRetryWindow + BodyRetryInterval)
	if wait := h.plan().Wait; wait != BodyRetryWindow {
		t.Fatalf("plan wait = %s, want the body window deadline %s", wait, BodyRetryWindow)
	}
}

// TestBodyRetryFollowsPlanWait 覆盖 R30 的生产轮询节奏：按 Plan.Wait 唤醒时，正文在第 2 次重读
// 出现就交付（不等满窗口）。
func TestBodyRetryFollowsPlanWait(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	missing := terminalMissingBodyRecord("A", testReadyAt, 200)
	h.readRound(ReadFull, missing)
	// 第 1 次重读：正文仍未出现。
	h.advance(h.plan().Wait)
	if retry := h.requireRead(ReadBodyRetry); len(retry.IDs) != 1 || retry.IDs[0] != "A" {
		t.Fatalf("body retry = %+v, want [A]", retry)
	}
	h.readRound(ReadBodyRetry, missing)
	// 第 2 次重读：正文到达，按完整记录交付。
	h.advance(h.plan().Wait)
	items := itemsOf(h.readRound(ReadBodyRetry, withBody(missing, "hello")))
	if len(items) != 1 {
		t.Fatalf("items = %+v, want one delivery", items)
	}
	if elapsed := h.at.Sub(testReadyAt); elapsed != 2*BodyRetryInterval {
		t.Fatalf("delivered after %s, want %s", elapsed, 2*BodyRetryInterval)
	}
	if !items[0].Capture.Completeness.Complete {
		t.Fatalf("completeness = %+v, want complete", items[0].Capture.Completeness)
	}
}

// TestBodyRetryDeliversAtWindowDeadline 覆盖 R30 超窗：按 Plan.Wait 唤醒时在 500 ms 截止点交付
// incomplete + body-missing，而不是被下一次空闲轮询推后。
func TestBodyRetryDeliversAtWindowDeadline(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	missing := terminalMissingBodyRecord("A", testReadyAt, 200)
	h.readRound(ReadFull, missing)
	var delivered *Item
	for delivered == nil {
		wait := h.plan().Wait
		if wait <= 0 || wait > BodyRetryInterval {
			t.Fatalf("plan wait = %s, want at most %s inside the body window", wait, BodyRetryInterval)
		}
		h.advance(wait)
		h.requireRead(ReadBodyRetry)
		delivered = firstItem(h.readRound(ReadBodyRetry, missing))
	}
	if elapsed := h.at.Sub(testReadyAt); elapsed != BodyRetryWindow {
		t.Fatalf("delivered after %s, want the window deadline %s", elapsed, BodyRetryWindow)
	}
	if !hasReason(delivered.Capture.Completeness, capture.ReasonBodyMissing) {
		t.Fatalf("completeness = %+v, want body-missing", delivered.Capture.Completeness)
	}
}

// TestBodyWindowExpiresDeliversIncomplete 覆盖 R30 超窗：照常交付，标 incomplete + body-missing。
func TestBodyWindowExpiresDeliversIncomplete(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	missing := terminalMissingBodyRecord("A", testReadyAt, 200)
	if items := itemsOf(h.readRound(ReadFull, missing)); len(items) != 0 {
		t.Fatalf("items = %+v, want none inside the body window", items)
	}
	retries := 0
	var delivered *Item
	for delivered == nil {
		if retries > 4*int(BodyRetryWindow/BodyRetryInterval) {
			t.Fatalf("body window did not converge after %d retries", retries)
		}
		if requests := grepRequests(h.plan(), ReadBodyRetry); len(requests) > 0 {
			retries++
			delivered = firstItem(h.readRound(ReadBodyRetry, missing))
			continue
		}
		h.tick(BodyRetryInterval)
	}
	if retries != int(BodyRetryWindow/BodyRetryInterval) {
		t.Fatalf("retries = %d, want %d", retries, int(BodyRetryWindow/BodyRetryInterval))
	}
	if delivered.Capture.Completeness.Complete {
		t.Fatalf("completeness = %+v, want incomplete", delivered.Capture.Completeness)
	}
	if !hasReason(delivered.Capture.Completeness, capture.ReasonBodyMissing) {
		t.Fatalf("completeness reasons = %v, want body-missing", delivered.Capture.Completeness.Reasons)
	}
}

// TestBodyWaitNotAppliedToSseOrDiscardedBody 覆盖“SSE 不等”与“body:false 不等”。
func TestBodyWaitNotAppliedToSseOrDiscardedBody(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*RecordResult)
	}{
		{name: "sse", mutate: func(record *RecordResult) { record.Sse = true }},
		{name: "discarded body", mutate: func(record *RecordResult) { record.BodyDiscarded = true }},
		{name: "aborted", mutate: func(record *RecordResult) {
			record.Capture.State = capture.StateAborted
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, "m:GET")
			h.lockTarget("A")
			missing := terminalMissingBodyRecord("A", testReadyAt, 200)
			testCase.mutate(&missing)
			events := h.readRound(ReadFull, missing)
			items := itemsOf(events)
			if len(items) != 1 {
				t.Fatalf("items = %+v, want immediate delivery", items)
			}
			if !hasReason(items[0].Capture.Completeness, capture.ReasonBodyMissing) {
				t.Fatalf("completeness = %+v, want body-missing kept", items[0].Capture.Completeness)
			}
			if requests := grepRequests(h.plan(), ReadBodyRetry); len(requests) != 0 {
				t.Fatalf("body retry planned for a record that can never gain a body: %+v", requests)
			}
		})
	}
}

// TestBodyWaitCountsAgainstTimeout 覆盖“正文等待计入 timeout”。
func TestBodyWaitCountsAgainstTimeout(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) { o.Timeout = 200 * time.Millisecond })
	h.lockTarget("A")
	h.advance(100 * time.Millisecond)
	h.readRound(ReadFull, terminalMissingBodyRecord("A", testReadyAt, 200))
	// 正文窗口内的重读时间还没到，timeout 先到（100 ms 后）：等待计入 timeout。
	events := h.tick(100 * time.Millisecond)
	summary := summaryOf(t, events)
	if summary.Matched || summary.Reason != SummaryTimeout {
		t.Fatalf("summary = %+v, want timeout", summary)
	}
	if summary.MatchedCount != 0 {
		t.Fatalf("matchedCount = %d, want 0 (the body window was cut by the timeout)", summary.MatchedCount)
	}
	if len(summary.PendingTargetIDs) != 1 || summary.PendingTargetIDs[0] != "A" {
		t.Fatalf("pending targets = %v, want [A]", summary.PendingTargetIDs)
	}
	if summary.WaitedMs != 200 {
		t.Fatalf("waitedMs = %d, want 200", summary.WaitedMs)
	}
}

// TestFinalFilterResultReportsFinalVersion 覆盖“锁定后不换请求”：最终求值变了也要如实交付。
func TestFinalFilterResultReportsFinalVersion(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	// 模拟最终读取看到不同事实（method 变了）：仍交付，但 finalFilterResult 报告 false。
	changed := terminalRecord("A", testReadyAt, 200, "ok")
	post := "POST"
	changed.Capture.Method = &post
	items := itemsOf(h.readRound(ReadFull, changed))
	if len(items) != 1 || items[0].Capture.TrafficID != "A" {
		t.Fatalf("items = %+v, want A delivered anyway", items)
	}
	if string(items[0].Observation.FinalFilterResult) != "false" {
		t.Fatalf("finalFilterResult = %q, want false", items[0].Observation.FinalFilterResult)
	}
	if !items[0].Observation.SelectedByFilter {
		t.Fatal("selectedByFilter must stay true: the record did match when selected")
	}
}
