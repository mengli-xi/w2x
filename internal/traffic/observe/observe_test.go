package observe

import (
	"testing"
	"time"

	"w2x/internal/traffic/filter"
)

// TestNewRejectsIncompleteInputs 覆盖装配期校验：缺依赖必须在这里报错，不能等到第一个请求之后。
func TestNewRejectsIncompleteInputs(t *testing.T) {
	compiled, err := filter.Compile("m:GET", filter.Options{})
	if err != nil {
		t.Fatalf("filter.Compile error = %v", err)
	}
	valid := Options{
		Filter:       compiled,
		Count:        1,
		Timeout:      time.Second,
		ReadyAt:      testReadyAt,
		Boundary:     Boundary{Kind: BoundaryEmpty},
		ReqCacheSize: 3000,
	}
	if _, err := New(valid); err != nil {
		t.Fatalf("New(valid) error = %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Options)
	}{
		{name: "missing filter", mutate: func(o *Options) { o.Filter = nil }},
		{name: "count zero", mutate: func(o *Options) { o.Count = 0 }},
		{name: "count too large", mutate: func(o *Options) { o.Count = MaxCount + 1 }},
		{name: "missing timeout", mutate: func(o *Options) { o.Timeout = 0 }},
		{name: "missing ready time", mutate: func(o *Options) { o.ReadyAt = time.Time{} }},
		{name: "missing cache size", mutate: func(o *Options) { o.ReqCacheSize = 0 }},
		{name: "unknown boundary", mutate: func(o *Options) { o.Boundary = Boundary{Kind: "somewhere"} }},
		{name: "end boundary without id", mutate: func(o *Options) { o.Boundary = Boundary{Kind: BoundaryEndID} }},
		{name: "empty boundary with id", mutate: func(o *Options) {
			o.Boundary = Boundary{Kind: BoundaryEmpty, EndID: "1-1"}
		}},
		{name: "comma in end id", mutate: func(o *Options) {
			o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "1-1,1-2"}
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			options := valid
			testCase.mutate(&options)
			if _, err := New(options); err == nil {
				t.Fatalf("New(%+v) must fail", options)
			}
		})
	}
}

// TestNewUsesProductionDefaults 用不注入 Limits 的真实构造函数走一遍首个发现与首次交付。
//
// 目的与仓库的“生产装配测试”约定一致：默认值必须落在真实构造路径上，而不是只补在内部副本里。
func TestNewUsesProductionDefaults(t *testing.T) {
	compiled, err := filter.Compile("m:GET", filter.Options{})
	if err != nil {
		t.Fatalf("filter.Compile error = %v", err)
	}
	observation, err := New(Options{
		Filter:       compiled,
		Count:        1,
		Timeout:      30 * time.Second,
		ReadyAt:      testReadyAt,
		Boundary:     Boundary{Kind: BoundaryEmpty},
		ReqCacheSize: 3000,
	})
	if err != nil {
		t.Fatalf("New error = %v", err)
	}
	if observation.limits != DefaultLimits() {
		t.Fatalf("limits = %+v, want %+v", observation.limits, DefaultLimits())
	}
	plan := observation.Plan(testReadyAt)
	if len(plan.Requests) != 1 || plan.Requests[0].Kind != ReadDiscovery {
		t.Fatalf("first plan = %+v, want one discovery request", plan.Requests)
	}
	if plan.Requests[0].Count != MaxDiscoveryCount {
		t.Fatalf("discovery count = %d, want %d", plan.Requests[0].Count, MaxDiscoveryCount)
	}
	result := ReadResult{
		Request: plan.Requests[0],
		NewIDs:  []string{"1-1"},
		LastID:  "1-1",
		Records: map[string]RecordResult{
			"1-1": terminalRecord("1-1", testReadyAt, 200, "ok"),
		},
	}
	events := observation.Apply(Round{Results: []ReadResult{result}, Source: testSource()}, testReadyAt)
	items := itemsOf(events)
	if len(items) != 1 {
		t.Fatalf("delivered items = %d, want 1", len(items))
	}
	if !observation.Done() {
		t.Fatal("delivering the only requested target must finish the observation")
	}
	if summary := summaryOf(t, events); summary.Reason != SummaryMatched {
		t.Fatalf("summary reason = %q, want %q", summary.Reason, SummaryMatched)
	}
}

// TestDiscoverySkipsBoundaryRecord 覆盖“只有边界之后出现的记录才能成为候选”。
func TestDiscoverySkipsBoundaryRecord(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) {
		o.Boundary = Boundary{Kind: BoundaryEndID, EndID: "100-1"}
	})
	read := h.requireRead(ReadDiscovery)
	if read.Cursor != "100-1" || !read.CheckAnchor {
		t.Fatalf("discovery request = %+v, want cursor 100-1 with anchor check", read)
	}
	h.discoveryRound(true, []string{"100-1", "100-2"},
		pendingRecord("100-1", testReadyAt),
		pendingRecord("100-2", testReadyAt.Add(time.Second)),
	)
	if h.obs.stats.SelectedTargets != 1 {
		t.Fatalf("selectedTargets = %d, want 1 (boundary record must not be a candidate)", h.obs.stats.SelectedTargets)
	}
	if _, ok := h.obs.entries["100-1"]; ok {
		t.Fatal("boundary record must not be tracked")
	}
	h.requireNoRead(ReadDiscovery)
	refresh := h.requireRead(ReadRefresh)
	if len(refresh.IDs) != 1 || refresh.IDs[0] != "100-2" {
		t.Fatalf("refresh ids = %v, want [100-2]", refresh.IDs)
	}
}

// TestDiscoveryEvaluationPaths 覆盖 false/true/unknown 三条路径。
func TestDiscoveryEvaluationPaths(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) { o.Count = 3 })
	events := h.discoveryRound(true, []string{"A", "B", "C"},
		terminalRecord("A", testReadyAt, 404, "nope"),
		terminalRecord("B", testReadyAt.Add(time.Second), 200, "ok"),
		pendingRecord("C", testReadyAt.Add(2*time.Second)),
	)
	items := itemsOf(events)
	if len(items) != 1 || items[0].Capture.TrafficID != "B" {
		t.Fatalf("delivered items = %+v, want only B", items)
	}
	if items[0].Observation.SelectionIndex != 0 || string(items[0].Observation.FinalFilterResult) != "true" {
		t.Fatalf("item observation = %+v, want index 0 and final result true", items[0].Observation)
	}
	if _, ok := h.obs.diagnostics["A"]; ok {
		t.Fatal("record proved false must not keep diagnostics")
	}
	if _, ok := h.obs.entries["A"]; ok {
		t.Fatal("record proved false must not be tracked")
	}
	if _, ok := h.obs.entries["C"]; !ok {
		t.Fatal("unknown in-flight record must be tracked as a candidate")
	}
	if diagnostics := h.obs.diagnosticsSummary(); diagnostics.UnknownCount != 1 ||
		diagnostics.UnknownByField[filter.FieldStatus] != 1 {
		t.Fatalf("diagnostics = %+v, want one unknown on status", diagnostics)
	}
}

// TestSelectionOrderAndDeliveryOrder 覆盖 count=2 时“锁定顺序”与“交付顺序”不同。
func TestSelectionOrderAndDeliveryOrder(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) { o.Count = 2 })
	h.discoveryRound(true, []string{"Y", "X"},
		pendingRecord("Y", testReadyAt.Add(time.Second)),
		pendingRecord("X", testReadyAt.Add(2*time.Second)),
	)
	if h.obs.stats.SelectedTargets != 2 {
		t.Fatalf("selectedTargets = %d, want 2", h.obs.stats.SelectedTargets)
	}
	if index := h.obs.entries["X"].selectionIndex; index != 0 {
		t.Fatalf("X selectionIndex = %d, want 0 (startedAt DESC)", index)
	}
	if index := h.obs.entries["Y"].selectionIndex; index != 1 {
		t.Fatalf("Y selectionIndex = %d, want 1", index)
	}
	first := itemsOf(h.readRound(ReadFull, terminalRecord("Y", testReadyAt.Add(time.Second), 200, "y")))
	if len(first) != 1 || first[0].Capture.TrafficID != "Y" || first[0].Observation.SelectionIndex != 1 {
		t.Fatalf("first delivery = %+v, want Y with selectionIndex 1", first)
	}
	events := h.readRound(ReadFull, terminalRecord("X", testReadyAt.Add(2*time.Second), 200, "x"))
	second := itemsOf(events)
	if len(second) != 1 || second[0].Capture.TrafficID != "X" || second[0].Observation.SelectionIndex != 0 {
		t.Fatalf("second delivery = %+v, want X with selectionIndex 0", second)
	}
	summary := summaryOf(t, events)
	if !summary.Matched || summary.MatchedCount != 2 || summary.Reason != SummaryMatched {
		t.Fatalf("summary = %+v, want matched with 2 delivered", summary)
	}
}

// TestSlotsFullStopsDiscoveryButKeepsRefresh 覆盖槽满后停止发现、继续刷新目标。
func TestSlotsFullStopsDiscoveryButKeepsRefresh(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) { o.Count = 1 })
	h.discoveryRound(true, []string{"A"}, pendingRecord("A", testReadyAt))
	if h.obs.selected != 1 {
		t.Fatalf("selected = %d, want 1", h.obs.selected)
	}
	h.requireNoRead(ReadDiscovery)
	// 锁定后立刻做一次存活核对（目标可能已经结束），之后每轮刷新。
	h.refreshRound(Liveness{ID: "A", Present: true})
	h.requireNoRead(ReadFull)

	// 目标每轮刷新：500 ms 内不发请求，到期后只发存活核对。
	h.advance(100 * time.Millisecond)
	if plan := h.plan(); len(plan.Requests) != 0 || plan.Wait != 400*time.Millisecond {
		t.Fatalf("plan = %+v wait = %s, want no request and 400ms wait", plan.Requests, plan.Wait)
	}
	h.advance(400 * time.Millisecond)
	h.refreshRound(Liveness{ID: "A", Present: true})
	h.requireNoRead(ReadFull)

	// 终态提示之后才做完整读取。
	h.advance(500 * time.Millisecond)
	h.refreshRound(Liveness{ID: "A", Present: true, Ended: true})
	full := h.requireRead(ReadFull)
	if len(full.IDs) != 1 || full.IDs[0] != "A" {
		t.Fatalf("full read ids = %v, want [A]", full.IDs)
	}
}

// TestTimeoutSummary 覆盖正常 timeout：matched=false、reason=timeout、有界 pending 事实。
func TestTimeoutSummary(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) {
		o.Count = 2
		o.Timeout = 2 * time.Second
	})
	h.discoveryRound(true, []string{"C"}, pendingRecord("C", testReadyAt))
	events := h.tick(2 * time.Second)
	summary := summaryOf(t, events)
	if summary.Matched || summary.Reason != SummaryTimeout {
		t.Fatalf("summary = %+v, want timeout with matched=false", summary)
	}
	if summary.RequestedCount != 2 || summary.MatchedCount != 0 || summary.WaitedMs != 2000 {
		t.Fatalf("summary counts = %+v", summary)
	}
	if summary.PendingCandidateCount != 1 || len(summary.PendingTargetIDs) != 0 {
		t.Fatalf("pending facts = %+v, want one candidate and no target", summary)
	}
	if summary.FilterDiagnostics.UnknownCount != 1 || summary.FilterDiagnostics.UnknownByField[filter.FieldStatus] != 1 {
		t.Fatalf("filter diagnostics = %+v", summary.FilterDiagnostics)
	}
	if summary.Stats.SelectedTargets != 0 || summary.Stats.DeliveredTargets != 0 {
		t.Fatalf("stats = %+v", summary.Stats)
	}
	if !h.obs.Done() {
		t.Fatal("timeout summary must finish the observation")
	}
	if summary.Source.Coverage.ReasonCodes[0] != "no-eviction-ledger" {
		t.Fatalf("source passthrough = %+v", summary.Source)
	}
}

// TestPlanWaitCapsAtDeadline 确认 Wait 不会睡过 timeout 截止。
func TestPlanWaitCapsAtDeadline(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) { o.Timeout = 300 * time.Millisecond })
	h.discoveryRound(true, []string{"A"}, pendingRecord("A", testReadyAt))
	h.advance(250 * time.Millisecond)
	// 喂一轮存活核对，把下一次目标刷新推到 +750ms（超过 deadline）。
	h.refreshRound(Liveness{ID: "A", Present: true})
	plan := h.plan()
	if len(plan.Requests) != 0 {
		t.Fatalf("plan requests = %+v, want none", plan.Requests)
	}
	if plan.Wait != 50*time.Millisecond {
		t.Fatalf("wait = %s, want 50ms (remaining timeout)", plan.Wait)
	}
	events := h.tick(50 * time.Millisecond)
	summary := summaryOf(t, events)
	if summary.Reason != SummaryTimeout {
		t.Fatalf("summary reason = %q, want timeout", summary.Reason)
	}
	if len(summary.PendingTargetIDs) != 1 || summary.PendingTargetIDs[0] != "A" {
		t.Fatalf("pending targets = %v, want [A]", summary.PendingTargetIDs)
	}
}

// TestSummaryAbsorbsCallerStats 覆盖调用方喂入的计数与 source DTO 透传。
func TestSummaryAbsorbsCallerStats(t *testing.T) {
	h := newHarness(t, "m:GET", func(o *Options) { o.Timeout = time.Second })
	round := Round{Stats: RoundStats{Polls: 3, ReadBytes: 1234, PushedDown: true}}
	events := h.apply(round)
	if len(events) != 0 {
		t.Fatalf("events = %+v, want none before timeout", events)
	}
	summary := summaryOf(t, h.tick(time.Second))
	if summary.Stats.Polls != 3 || summary.Stats.ReadBytes != 1234 || !summary.Stats.PushedDown {
		t.Fatalf("stats = %+v", summary.Stats)
	}
	if summary.Source.SessionID != testSource().SessionID || summary.Source.Kind != "whistle-cache" {
		t.Fatalf("source = %+v, want passthrough", summary.Source)
	}
}

// TestPushdownIsForwarded 确认 URL 下推条件进入发现请求。
func TestPushdownIsForwarded(t *testing.T) {
	h := newHarness(t, "https://api.example.com/v1")
	read := h.requireRead(ReadDiscovery)
	if read.URL == "" {
		t.Fatal("discovery request must carry the pushdown URL")
	}
}

// TestDiscoveryBacklogContinuesImmediately 覆盖“满页立即续读、未满页回到空闲间隔”。
func TestDiscoveryBacklogContinuesImmediately(t *testing.T) {
	h := newHarness(t, "s:200", func(o *Options) {
		o.Count = 5
		o.PageSize = 2
	})
	h.discoveryRound(true, []string{"C1", "C2"},
		pendingRecord("C1", testReadyAt),
		pendingRecord("C2", testReadyAt.Add(time.Second)),
	)
	plan := h.plan()
	read := h.requireRead(ReadDiscovery)
	if read.Cursor != "C2" || read.Count != 2 {
		t.Fatalf("backlog discovery = %+v, want cursor C2 count 2", read)
	}
	if plan.Wait != 0 {
		t.Fatalf("backlog wait = %s, want 0", plan.Wait)
	}
	// 未满页：Whistle 已在这次请求里扫到当时缓存末尾，回到空闲间隔。
	h.discoveryRound(true, []string{"C3"}, pendingRecord("C3", testReadyAt.Add(2*time.Second)))
	h.requireNoRead(ReadDiscovery)
	if plan := h.plan(); plan.Wait != IdlePollInterval {
		t.Fatalf("wait = %s, want %s", plan.Wait, IdlePollInterval)
	}
}

// TestTerminalHintWithoutEndTimeRetries 覆盖“终态提示与完整读取不一致”的有界重读。
func TestTerminalHintWithoutEndTimeRetries(t *testing.T) {
	h := newHarness(t, "m:GET")
	h.lockTarget("A")
	stillInFlight := pendingRecord("A", testReadyAt)
	if items := itemsOf(h.readRound(ReadFull, stillInFlight)); len(items) != 0 {
		t.Fatalf("items = %+v, want no immediate delivery", items)
	}
	h.advance(50 * time.Millisecond)
	retry := h.requireRead(ReadBodyRetry)
	if len(retry.IDs) != 1 || retry.IDs[0] != "A" {
		t.Fatalf("retry ids = %v, want [A]", retry.IDs)
	}
	// 窗口到点后按当前事实交付：不把源侧不一致当成永久缺失。
	for step := 0; step < 20; step++ {
		if events := h.readRound(ReadBodyRetry, stillInFlight); len(itemsOf(events)) == 1 {
			if h.obs.entries["A"].role != roleDelivered {
				t.Fatalf("role = %v, want delivered", h.obs.entries["A"].role)
			}
			return
		}
		h.advance(50 * time.Millisecond)
	}
	t.Fatal("inconsistent terminal hint never converged to a delivery")
}
