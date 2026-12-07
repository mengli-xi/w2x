package observe

import (
	"reflect"
	"testing"
	"time"
)

// TestAnchorEvictedReanchors 覆盖 R31 的允许分支：最近一次成功轮询不久、最近见过的 ID 里还有一条
// 仍在缓存时，用一次批量核对重新锚定，并把 anchor-evicted-reanchored 记进 coverage。
//
// 依据契约 §15.5/§15.6：清理只删更旧的位置，因此锚定到“最新仍存在”的那条 ID 不会漏请求。核对必须
// 是一次批量 ids 刷新，不能每条 ID 发一次请求。
func TestAnchorEvictedReanchors(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) {
		o.Count = 3
		o.Timeout = 20 * time.Second
		o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "B0"}
	})
	h.discoveryRound(true, []string{"P1", "P2"},
		pendingRecord("P1", testReadyAt), pendingRecord("P2", testReadyAt.Add(time.Second)))
	if h.obs.cursor != "P2" {
		t.Fatalf("cursor = %q, want P2", h.obs.cursor)
	}
	h.advance(10 * time.Second)
	// 锚点 P2 被清理：本轮记录来自上游静默回退，不能当新记录使用。
	events := h.discoveryRound(false, []string{"GHOST"}, pendingRecord("GHOST", testReadyAt.Add(9*time.Second)))
	if failure := findFailure(events); failure != nil {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	if _, ok := h.obs.entries["GHOST"]; ok {
		t.Fatal("records from the upstream fallback page must not be treated as new")
	}
	// 一次批量核对问“最近见过的 ID 里哪些还在”，而不是逐个 ID 探测；锚点自己已经核对失败，
	// 不再重复问它，其余按最新优先。
	probe := h.requireRead(ReadAnchorProbe)
	if !reflect.DeepEqual(probe.IDs, []string{"P1", "B0"}) {
		t.Fatalf("anchor probe ids = %v, want [P1 B0]", probe.IDs)
	}
	if requests := h.plan().Requests; len(requests) != 1 {
		t.Fatalf("plan requests = %+v, want exactly one anchor probe", requests)
	}
	// P1 与 B0 都还在：重新锚定到最新仍存在的 P1。
	if events := h.anchorProbeRound(map[string]bool{"P1": true, "B0": true}); findFailure(events) != nil {
		t.Fatalf("unexpected failure: %+v", findFailure(events))
	}
	if h.obs.cursor != "P1" {
		t.Fatalf("cursor = %q, want the newest present id P1", h.obs.cursor)
	}
	if reasons := h.obs.CoverageReasons(); len(reasons) != 1 || reasons[0] != ReasonAnchorEvictedReanchored {
		t.Fatalf("coverage reasons = %v, want [%s]", reasons, ReasonAnchorEvictedReanchored)
	}
	h.advance(IdlePollInterval)
	read := h.requireRead(ReadDiscovery)
	if read.Cursor != "P1" || !read.CheckAnchor {
		t.Fatalf("next discovery = %+v, want cursor P1 with anchor check", read)
	}
	// 重新锚定成功后继续正常发现。
	h.discoveryRound(true, []string{"P3"}, pendingRecord("P3", testReadyAt.Add(11*time.Second)))
	if h.obs.stats.SelectedTargets != 3 {
		t.Fatalf("selectedTargets = %d, want 3", h.obs.stats.SelectedTargets)
	}
	if h.obs.needsDiscovery() {
		t.Fatal("all slots are filled, discovery must stop")
	}
	summary := summaryOf(t, h.tick(10*time.Second))
	if summary.Source.Coverage.ReasonCodes[len(summary.Source.Coverage.ReasonCodes)-1] != ReasonAnchorEvictedReanchored {
		t.Fatalf("summary coverage = %v, want the reanchor code appended", summary.Source.Coverage.ReasonCodes)
	}
}

// TestAnchorProbeSkipsTheFailedAnchor 覆盖“已失效的锚点不能当选新锚点”。
//
// 契约 §15.6：缓存超限时保留分支会对 startTime 超过 6 分钟的在途记录调用 abort(true)——清空捕获
// 数据但保留记录。这种记录的 composerTime 已经缺失（锚点核对失败）却仍在 ids 里；重新锚定到它会让
// 每次发现都立刻再次失效，所以核对只问其他见过的 ID。
func TestAnchorProbeSkipsTheFailedAnchor(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) {
		o.Count = 2
		o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "B0"}
	})
	h.discoveryRound(true, []string{"A"}, pendingRecord("A", testReadyAt))
	h.advance(10 * time.Second)
	h.discoveryRound(false, nil)
	probe := h.requireRead(ReadAnchorProbe)
	if !reflect.DeepEqual(probe.IDs, []string{"B0"}) {
		t.Fatalf("anchor probe ids = %v, want only the older seen id B0", probe.IDs)
	}
}

// TestAnchorEvictedFallsBackToRetentionStart 覆盖 R31 的老化分支：一条见过的 ID 都不剩，但最新见过
// 的记录已于 2 分钟前结束——老化清理可以解释它的消失，从保留窗口开头续读。
//
// 续读页里 startTime 早于 ready 的记录是 ready 时就已在缓存里的旧请求，不能成为候选（R35）。
func TestAnchorEvictedFallsBackToRetentionStart(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) {
		o.Count = 2
		o.Timeout = 10 * time.Minute
		o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "B0"}
	})
	// A 在 ready+10s 结束；之后一次成功轮询把 lastDiscoveryAt 推到 ready+2m20s。
	h.discoveryRound(true, []string{"A"}, terminalRecord("A", testReadyAt.Add(10*time.Second), 200, "ok"))
	h.advance(2*time.Minute + 20*time.Second)
	h.discoveryRound(true, nil)
	// now = ready+2m30s：A 的 endTime 早于 now−2min，老化清理正好会删掉它。
	h.advance(10 * time.Second)
	events := h.discoveryRound(false, nil)
	if failure := findFailure(events); failure != nil {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	if events := h.anchorProbeRound(map[string]bool{}); findFailure(events) != nil {
		t.Fatalf("unexpected failure: %+v", findFailure(events))
	}
	if h.obs.cursor != "" {
		t.Fatalf("cursor = %q, want the retention window start", h.obs.cursor)
	}
	if reasons := h.obs.CoverageReasons(); len(reasons) != 1 || reasons[0] != ReasonAnchorEvictedReanchored {
		t.Fatalf("coverage reasons = %v, want [%s]", reasons, ReasonAnchorEvictedReanchored)
	}
	h.advance(IdlePollInterval)
	read := h.requireRead(ReadDiscovery)
	if read.Cursor != "" || read.CheckAnchor {
		t.Fatalf("next discovery = %+v, want cursor from the cache start without anchor check", read)
	}
	// 回退页：保留窗口开头既有 ready 之前的旧请求，也有 ready 之后的新请求。
	old := terminalRecord("OLD", testReadyAt.Add(-time.Hour), 200, "old")
	fresh := terminalRecord("NEW1", testReadyAt.Add(time.Second), 200, "new")
	h.discoveryRound(false, []string{"OLD", "NEW1"}, old, fresh)
	if _, ok := h.obs.entries["OLD"]; ok {
		t.Fatal("a request that started before ready must not become a candidate")
	}
	if _, ok := h.obs.entries["NEW1"]; !ok {
		t.Fatal("a request that started after ready must be considered")
	}
}

// TestAnchorEvictedAfterLongRunningAnchor 覆盖主场景：锚点第一次看到时还在途（长请求），之后结束并
// 被老化清掉。
//
// 安静期间我们不会再从发现页读到锚点那条记录，只能靠锚点核对的 composerTime 刷新它的 endTime。
// 不刷新就会拿“第一次看到时还在途”的旧事实，把老化误判成截断。
func TestAnchorEvictedAfterLongRunningAnchor(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) {
		o.Count = 2
		o.Timeout = 10 * time.Minute
		o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "B0"}
	})
	// A 在发现页里还在途。
	h.discoveryRound(true, []string{"A"}, pendingRecord("A", testReadyAt))
	// 设备安静下来：A 于 ready+10s 结束，2 分钟后被老化清掉；锚点核对回填它的 endTime。
	h.advance(2*time.Minute + 20*time.Second)
	h.anchorTime = anchorEndedAt(testReadyAt.Add(10 * time.Second))
	h.discoveryRound(true, nil)
	h.advance(10 * time.Second)
	h.discoveryRound(false, nil)
	events := h.anchorProbeRound(map[string]bool{})
	if failure := findFailure(events); failure != nil {
		t.Fatalf("aging must be explainable, got failure: %+v", failure.Details)
	}
	if h.obs.cursor != "" {
		t.Fatalf("cursor = %q, want the retention window start", h.obs.cursor)
	}
}

// TestAnchorEvictedByTruncationFails 覆盖 R31 的截断分支：最新见过的记录还在途、结束不到 2 分钟，
// 或没有记录事实——老化都删不掉它，只有前缀截断能，可能已有请求被截断而 w2x 没读到。
func TestAnchorEvictedByTruncationFails(t *testing.T) {
	cases := []struct {
		name string
		// ids 是第一次发现页的 newIds。
		ids []string
		// records 是第一次发现页能读到的记录（缺记录表示形状漂移）。
		records []RecordResult
	}{
		{name: "in flight", ids: []string{"A"}, records: []RecordResult{pendingRecord("A", testReadyAt)}},
		{name: "ended less than two minutes ago", ids: []string{"A"},
			records: []RecordResult{terminalRecord("A", testReadyAt.Add(50*time.Second), 200, "ok")}},
		{name: "no record facts", ids: []string{"A"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, "m:GET", func(o *Options) {
				o.Count = 2
				o.ReqCacheSize = 600
				o.Timeout = 10 * time.Minute
				o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "B0"}
			})
			h.discoveryRound(true, nil)
			h.advance(time.Minute)
			h.discoveryRound(true, testCase.ids, testCase.records...)
			h.advance(10 * time.Second)
			events := h.discoveryRound(false, nil)
			if failure := findFailure(events); failure != nil {
				t.Fatalf("unexpected failure before the probe: %+v", failure)
			}
			events = h.anchorProbeRound(map[string]bool{})
			failure := failureOf(t, events)
			if failure.Code != CodeBoundaryLost || failure.Details["reason"] != "anchor-truncated" {
				t.Fatalf("failure = %+v, want boundary lost with anchor-truncated", failure)
			}
			if failure.Details["reqCacheSize"] != 600 {
				t.Fatalf("failure details = %+v, want reqCacheSize 600", failure.Details)
			}
			if !h.obs.Done() {
				t.Fatal("boundary loss must finish the observation")
			}
		})
	}
}

// TestAnchorEvictedAfterTwoMinutesFails 覆盖 R31：上一轮成功轮询超过 2 分钟就报边界失效。
func TestAnchorEvictedAfterTwoMinutesFails(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) {
		o.Count = 2
		o.Timeout = 10 * time.Minute
		o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "B0"}
	})
	h.discoveryRound(true, []string{"P1"}, pendingRecord("P1", testReadyAt))
	h.advance(3 * time.Minute)
	events := h.discoveryRound(false, []string{"X"}, pendingRecord("X", testReadyAt.Add(2*time.Minute)))
	failure := failureOf(t, events)
	if failure.Code != CodeBoundaryLost {
		t.Fatalf("failure code = %q, want %q", failure.Code, CodeBoundaryLost)
	}
	if failure.Details["reason"] != "poll-stale" {
		t.Fatalf("failure details = %+v, want reason poll-stale", failure.Details)
	}
	if !h.obs.Done() {
		t.Fatal("boundary loss must finish the observation")
	}
}

// TestAnchorLostAfterSlotsFullIsNotAnError 覆盖 DESIGN §5.5：槽满后锚点丢失不报错。
func TestAnchorLostAfterSlotsFullIsNotAnError(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.discoveryRound(true, []string{"A"}, pendingRecord("A", testReadyAt))
	// 调用方可能还有一轮在途的发现请求；槽已满时它的锚点核对结果不构成错误。
	events := h.apply(Round{Results: []ReadResult{{
		Request:       Read{Kind: ReadDiscovery, Cursor: "A", Count: 100, CheckAnchor: true},
		NewIDs:        []string{"Z"},
		AnchorPresent: false,
		Records:       map[string]RecordResult{"Z": pendingRecord("Z", testReadyAt)},
	}}})
	if failure := findFailure(events); failure != nil {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	if _, ok := h.obs.entries["Z"]; ok {
		t.Fatal("records from an untrusted page must not become candidates")
	}
	// 已锁定的目标仍然可以正常核对与交付。
	h.refreshRound(Liveness{ID: "A", Present: true, Ended: true})
	items := itemsOf(h.readRound(ReadFull, terminalRecord("A", testReadyAt, 200, "ok")))
	if len(items) != 1 {
		t.Fatalf("items = %+v, want one delivery", items)
	}
}

// findFailure 返回事件里的 failure（没有时返回 nil）。
func findFailure(events []Event) *failureView {
	for _, event := range events {
		if event.Kind == EventFailure && event.Failure != nil {
			return &failureView{Code: event.Failure.Code, Details: event.Failure.Details}
		}
	}
	return nil
}

// failureView 是测试用的失败事实视图。
type failureView struct {
	Code    string
	Details map[string]any
}
