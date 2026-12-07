package source

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/whistle/getdata"
)

// visitIDs 记录回调收到的 traffic ID。
type visitIDs struct {
	ids    []string
	states []capture.State
}

// visit 是标准的回调实现。
func (v *visitIDs) visit(record capture.Capture) error {
	v.ids = append(v.ids, record.TrafficID)
	v.states = append(v.states, record.State)
	return nil
}

// TestScanStopsAtEndBoundary 覆盖不下推时的停止条件：读到扫描开始时固定的 endId 就停。
func TestScanStopsAtEndBoundary(t *testing.T) {
	boundary := "r3"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)},
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(2,
			[]string{"r1", "r2"},
			map[string]getdata.Record{"r1": record("r1", "https://example.test/1", 1000),
				"r2": record("r2", "https://example.test/2", 2000)},
			stringPtr("r2"), &boundary)},
		{kind: getdata.KindComposerTime, cursor: "-1", response: composerProbeResponse(true)},
		{kind: getdata.KindDiscover, cursor: "r2", response: discoverPage(2,
			[]string{"r3"},
			map[string]getdata.Record{"r3": record("r3", "https://example.test/3", 3000)},
			stringPtr("r3"), &boundary)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})

	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: visitor.visit})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !client.exhausted() {
		t.Fatalf("unused scripted steps: %d", len(client.steps)-client.index)
	}
	if len(visitor.ids) != 3 || visitor.ids[0] != "r1" || visitor.ids[1] != "r2" || visitor.ids[2] != "r3" {
		t.Fatalf("visited = %v", visitor.ids)
	}
	if result.Evaluated != 3 || result.Skipped != 0 || result.Pages != 2 {
		t.Fatalf("result = %+v", result)
	}
	if result.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
	if result.PushedDown {
		t.Fatal("scan reported pushdown without one")
	}
	// 读取字节包含 endId 探针与本页响应。
	if result.ReadBytes != 64+1024+64+1024 {
		t.Fatalf("readBytes = %d", result.ReadBytes)
	}
	assertCleanSource(t, result.Source)
}

// TestScanStopsInsidePageAtEndBoundary 锁住 traffic-source.md §3.1 的承诺：扫描期间新增的记录不会被
// 读到。
//
// Whistle 的发现页按 cursor 返回，并不知道 w2x 固定的 endId，所以边界可能落在页中间：boundary
// 之后还有扫描开始后新进来的记录。必须读到 boundary（含）立即停止，既不能把后续记录交给回调，
// 也不能继续翻页——否则 scannedCount 会把扫描期间新增的记录算进本次结果。
func TestScanStopsInsidePageAtEndBoundary(t *testing.T) {
	boundary := "r2"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)},
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(3,
			[]string{"r1", "r2", "r3"},
			map[string]getdata.Record{
				"r1": record("r1", "https://example.test/1", 1000),
				"r2": record("r2", "https://example.test/2", 2000),
				// r3 是扫描开始后新进来的记录：不属于本次边界，不能被求值。
				"r3": record("r3", "https://example.test/3", 3000),
			},
			stringPtr("r3"), &boundary)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: visitor.visit})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(visitor.ids) != 2 || visitor.ids[0] != "r1" || visitor.ids[1] != "r2" {
		t.Fatalf("visited = %v", visitor.ids)
	}
	if result.Evaluated != 2 || result.Pages != 1 {
		t.Fatalf("result = %+v", result)
	}
	if result.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
	// 边界落在页中间时不能再请求下一页：脚本里没有后续步骤，多一次调用会让假端口报错。
	if !client.exhausted() {
		t.Fatalf("unused scripted steps: %d", len(client.steps)-client.index)
	}
	assertCleanSource(t, result.Source)
}

// TestScanStopsWhenPushedPageIsNotFull 覆盖下推时的停止条件：本页未满说明已扫到当时末尾。
func TestScanStopsWhenPushedPageIsNotFull(t *testing.T) {
	boundary := "e1"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(2,
			[]string{"r1"},
			map[string]getdata.Record{"r1": record("r1", "https://api.example.test/1", 1000)},
			stringPtr("r1"), &boundary)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{
		Pushdown: filter.Pushdown{Applied: true, URL: ".example.test/1", Field: filter.FieldURL},
		Visit:    visitor.visit,
	})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !result.PushedDown || result.StopReason != StopScannedTail {
		t.Fatalf("result = %+v", result)
	}
	if len(visitor.ids) != 1 || visitor.ids[0] != "r1" {
		t.Fatalf("visited = %v", visitor.ids)
	}
	// 下推时不需要 endId 探针：脚本里没有 end-probe 步骤，多一次调用会让假端口报错。
	if !client.exhausted() {
		t.Fatalf("unused scripted steps: %d", len(client.steps)-client.index)
	}
	assertCleanSource(t, result.Source)
}

// TestScanStopsWhenPushedPageHasNoLastID 覆盖“lastId 缺失就停”。
func TestScanStopsWhenPushedPageHasNoLastID(t *testing.T) {
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(2,
			[]string{"r1"},
			map[string]getdata.Record{"r1": record("r1", "https://example.test/1", 1000)},
			nil, nil)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	result, err := reader.Scan(context.Background(), ScanOptions{
		Pushdown: filter.Pushdown{Applied: true, URL: "example.test"},
		Visit:    func(capture.Capture) error { return nil },
	})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if result.StopReason != StopScannedTail {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
}

// TestScanReportsCursorLossAndKeepsReading 覆盖 cursor 被清理：known-gap + 按同一 cursor 链续读。
func TestScanReportsCursorLossAndKeepsReading(t *testing.T) {
	boundary := "r5"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)},
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(2,
			[]string{"r1", "r2"},
			map[string]getdata.Record{"r1": record("r1", "https://example.test/1", 1000),
				"r2": record("r2", "https://example.test/2", 2000)},
			stringPtr("r2"), &boundary)},
		// 第二页之前确认锚点 r2 仍在缓存。
		{kind: getdata.KindComposerTime, cursor: "-1", response: composerProbeResponse(true)},
		{kind: getdata.KindDiscover, cursor: "r2", response: discoverPage(2,
			[]string{"r3", "r4"},
			map[string]getdata.Record{"r3": record("r3", "https://example.test/3", 3000),
				"r4": record("r4", "https://example.test/4", 4000)},
			stringPtr("r4"), &boundary)},
		// r4 已被清理：Whistle 静默从保留窗口开头继续，本次扫描必须把这个缺口报出来。
		{kind: getdata.KindComposerTime, cursor: "-1", response: composerProbeResponse(false)},
		{kind: getdata.KindDiscover, cursor: "r4", response: discoverPage(2,
			[]string{"r5"},
			map[string]getdata.Record{"r5": record("r5", "https://example.test/5", 5000)},
			stringPtr("r5"), &boundary)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: visitor.visit})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !client.exhausted() {
		t.Fatalf("unused scripted steps: %d", len(client.steps)-client.index)
	}
	if len(visitor.ids) != 5 {
		t.Fatalf("visited = %v", visitor.ids)
	}
	if result.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
	if result.Source.Coverage.Continuity != ContinuityKnownGap {
		t.Fatalf("continuity = %s", result.Source.Coverage.Continuity)
	}
	reasons := result.Source.Coverage.ReasonCodes
	if len(reasons) != 2 || reasons[0] != ReasonNoEvictionLedger || reasons[1] != ReasonCursorMissingDuringScan {
		t.Fatalf("reasons = %v", reasons)
	}
}

// TestScanKeepsScanningWhenEstimateShrinksPages 覆盖“估算把每页 count 压小”后的预算口径。
//
// 单条记录占满一次响应上限时，下一轮的 count 会被估算压到 1（见 getdata.NextDiscoveryCount），
// 读完整段保留缓存需要的页数因此可以远超“按配置页大小折算的页数”。预算按**已扫描记录条数**计算，
// 这种正常扫描不能被误判成 page-budget 截断：旧口径（⌈3 × 600 / 100⌉ + 10 = 28 页）会在这里只读到
// 28 条就停下，把能扫完的缓存报成 known-gap。
func TestScanKeepsScanningWhenEstimateShrinksPages(t *testing.T) {
	const (
		cacheSize = 600
		records   = 60
	)
	boundary := fmt.Sprintf("r%d", records)
	steps := []step{{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)}}
	cursor := getdata.InitialCursor
	for index := 1; index <= records; index++ {
		id := fmt.Sprintf("r%d", index)
		page := discoverPage(1,
			[]string{id},
			map[string]getdata.Record{id: record(id, fmt.Sprintf("https://example.test/%d", index), float64(index*1000))},
			stringPtr(id), &boundary)
		// 单条记录就占满一次响应上限：估算只能把下一页压到最小页大小。
		page.BodyBytes = int(getdata.DefaultMaxResponseBytes)
		if index > 1 {
			steps = append(steps, step{kind: getdata.KindComposerTime, cursor: "-1",
				response: composerProbeResponse(true)})
		}
		steps = append(steps, step{kind: getdata.KindDiscover, cursor: cursor, response: page})
		cursor = id
	}
	client := &fakeGetData{t: t, steps: steps}
	state := runningFixture(fixtureIncarnation, cacheSize)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: visitor.visit})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !client.exhausted() {
		t.Fatalf("unused scripted steps: %d", len(client.steps)-client.index)
	}
	if len(visitor.ids) != records || result.Evaluated != records || result.Pages != records {
		t.Fatalf("visited %d, evaluated %d, pages %d, want %d", len(visitor.ids), result.Evaluated,
			result.Pages, records)
	}
	if result.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s, want %s", result.StopReason, StopEndBoundary)
	}
	assertCleanSource(t, result.Source)
}

// TestScanStopsAtPageBudget 覆盖发现预算：上游一直返回满页时仍然会停下。
//
// 预算按记录数计（3 × reqCacheSize + 余量），页大小不再参与折算，所以“每页都满”只是让它按预算
// 停下的一种最坏输入，而不是唯一触发条件；触顶仍记 scan-page-budget。
func TestScanStopsAtPageBudget(t *testing.T) {
	// reqCacheSize=1、页大小 2：预算 = 3 × 1 + 10 × 2 = 23 条记录，12 页各 2 条会越过它。
	state := runningFixture(fixtureIncarnation, 1)
	boundary := "never"
	steps := []step{{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)}}
	cursor := "0"
	for page := 0; page < 12; page++ {
		first := record("r"+string(rune('a'+page))+"1", "https://example.test/x", 1000)
		second := record("r"+string(rune('a'+page))+"2", "https://example.test/y", 2000)
		last := second.ID
		if page > 0 {
			steps = append(steps, step{kind: getdata.KindComposerTime, cursor: "-1",
				response: composerProbeResponse(true)})
		}
		steps = append(steps, step{kind: getdata.KindDiscover, cursor: cursor, response: discoverPage(2,
			[]string{first.ID, second.ID},
			map[string]getdata.Record{first.ID: first, second.ID: second},
			&last, &boundary)})
		cursor = last
	}
	client := &fakeGetData{t: t, steps: steps}
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client,
		Limits{PageSize: 2})
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: func(capture.Capture) error { return nil }})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if result.StopReason != StopPageBudget {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
	if result.Pages != 12 {
		t.Fatalf("pages = %d, want 12", result.Pages)
	}
	if result.Evaluated != 24 {
		t.Fatalf("evaluated = %d, want 24", result.Evaluated)
	}
	if result.Source.Coverage.Continuity != ContinuityKnownGap {
		t.Fatalf("continuity = %s", result.Source.Coverage.Continuity)
	}
	reasons := result.Source.Coverage.ReasonCodes
	if len(reasons) != 2 || reasons[1] != ReasonScanPageBudget {
		t.Fatalf("reasons = %v", reasons)
	}
}

// TestScanStopsWhenVisitorFails 覆盖回调错误：立即停止并原样返回调用方的错误。
func TestScanStopsWhenVisitorFails(t *testing.T) {
	boundary := "e3"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)},
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(2,
			[]string{"r1", "r2"},
			map[string]getdata.Record{"r1": record("r1", "https://example.test/1", 1000),
				"r2": record("r2", "https://example.test/2", 2000)},
			stringPtr("r2"), &boundary)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	stop := errors.New("visitor failed")
	visited := 0
	_, err := reader.Scan(context.Background(), ScanOptions{Visit: func(capture.Capture) error {
		visited++
		return stop
	}})
	if !errors.Is(err, stop) {
		t.Fatalf("error = %v, want the visitor error", err)
	}
	if visited != 1 {
		t.Fatalf("visited = %d, want 1 (stop after the failing record)", visited)
	}
	if client.index != len(client.steps) {
		t.Fatalf("scan kept reading after the callback failed: %d/%d", client.index, len(client.steps))
	}
}

// TestScanHonoursCancellation 覆盖 context 取消：不继续读，返回 CLI_COMMAND_CANCELLED。
func TestScanHonoursCancellation(t *testing.T) {
	state := runningFixture(fixtureIncarnation, 600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &fakeGetData{t: t}
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	_, err := reader.Scan(ctx, ScanOptions{Visit: func(capture.Capture) error { return nil }})
	requireCode(t, err, protocol.CodeCancelled)
}

// TestScanReportsSourceChange 覆盖扫描结束后源换代：不返回混合两代实例的结果。
func TestScanReportsSourceChange(t *testing.T) {
	boundary := "r1"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)},
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(2,
			[]string{"r1"},
			map[string]getdata.Record{"r1": record("r1", "https://example.test/1", 1000)},
			stringPtr("r1"), &boundary)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	states := &fakeStates{state: state}
	// 第 2 次读取是扫描结束后的复核：此时 Session 已被重启。
	states.hook = func(read int, current session.State) session.State {
		if read == 2 {
			// 第 2 次读取是扫描结束后的复核：此时 Session 已被重启成新 incarnation。
			return runningFixture(fixtureNextEpoch, 600)
		}
		return current
	}
	reader := newReader(t, &fakeTargets{state: state}, states, &fakeRuntime{}, client, Limits{})
	_, err := reader.Scan(context.Background(), ScanOptions{Visit: func(capture.Capture) error { return nil }})
	if err == nil {
		t.Fatal("scan accepted a mixed-generation result")
	}
	requireCode(t, err, CodeSessionChanged)
}

// TestScanSkipsRecordsThatCannotBeNormalized 覆盖单条记录不可用：跳过并计数，不整页失败。
func TestScanSkipsRecordsThatCannotBeNormalized(t *testing.T) {
	boundary := "r2"
	broken := record("r2", "https://example.test/2", 2000)
	broken.StartTime = getdata.StringField("not-a-number")
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindEndProbe, response: endProbeResponse(&boundary)},
		{kind: getdata.KindDiscover, cursor: "0", response: discoverPage(2,
			[]string{"r1", "r2"},
			map[string]getdata.Record{"r1": record("r1", "https://example.test/1", 1000), "r2": broken},
			stringPtr("r2"), &boundary)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: visitor.visit})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(visitor.ids) != 1 || visitor.ids[0] != "r1" || result.Skipped != 1 || result.Evaluated != 1 {
		t.Fatalf("visited = %v, result = %+v", visitor.ids, result)
	}
}

// TestScanStopsOnEmptyCache 覆盖空缓存：不做任何发现请求。
func TestScanStopsOnEmptyCache(t *testing.T) {
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindEndProbe, response: endProbeResponse(nil)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: visitor.visit})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !client.exhausted() || len(visitor.ids) != 0 || result.Pages != 0 {
		t.Fatalf("result = %+v, visited = %v", result, visitor.ids)
	}
	if result.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
	assertCleanSource(t, result.Source)
}

// TestScanRequiresVisitor 覆盖漏传回调：内部错误而不是静默读完整缓存。
func TestScanRequiresVisitor(t *testing.T) {
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{},
		&fakeGetData{t: t}, Limits{})
	_, err := reader.Scan(context.Background(), ScanOptions{})
	requireCode(t, err, protocol.CodeInternal)
}

// assertCleanSource 断言 history 查询的 source DTO 形状与“无已知缺口”的默认结论。
func assertCleanSource(t *testing.T, source Source) {
	t.Helper()
	if source.Kind != KindWhistleCache || source.SessionID != fixtureSessionID ||
		source.SourceEpoch != fixtureIncarnation {
		t.Fatalf("source = %+v", source)
	}
	if source.ReadStartedAt == "" || source.ReadEndedAt == "" || source.ReadStartedAt > source.ReadEndedAt {
		t.Fatalf("read interval = %s..%s", source.ReadStartedAt, source.ReadEndedAt)
	}
	if source.Coverage.Scope != ScopeRetainedCache || source.Coverage.Continuity != ContinuityUnknown {
		t.Fatalf("coverage = %+v", source.Coverage)
	}
	if len(source.Coverage.ReasonCodes) != 1 || source.Coverage.ReasonCodes[0] != ReasonNoEvictionLedger {
		t.Fatalf("reasons = %v", source.Coverage.ReasonCodes)
	}
}
