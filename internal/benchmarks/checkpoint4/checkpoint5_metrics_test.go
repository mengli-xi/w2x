package checkpoint4

import (
	"os"
	"path/filepath"
	"testing"
)

// intPtrOf 返回 int 指针（测试辅助）。
func intPtrOf(value int) *int { return &value }

// int64PtrOf 返回 int64 指针（测试辅助）。
func int64PtrOf(value int64) *int64 { return &value }

// floatPtrOf 返回 float64 指针（测试辅助）。
func floatPtrOf(value float64) *float64 { return &value }

// boolPtrOf 返回 bool 指针（测试辅助）。
func boolPtrOf(value bool) *bool { return &value }

// TestSummarizeCheckpoint5SearchCase 覆盖延迟、读取量与超时计数。
func TestSummarizeCheckpoint5SearchCase(t *testing.T) {
	spec := SearchCaseSpec{Label: "url-pushdown", Filter: "bench/seed/hot", ExpectPushdown: true}
	runs := []Checkpoint5SearchRun{
		{Index: 1, DurationMs: 100, ExitCode: 0, OK: true,
			ReadBytes: int64PtrOf(1000), ScannedCount: intPtrOf(10), MatchedCount: intPtrOf(2),
			ReturnedCount: intPtrOf(2), Truncated: boolPtrOf(false), PushdownApplied: boolPtrOf(true),
			PushdownURL: "bench/seed/hot"},
		{Index: 2, DurationMs: 300, ExitCode: 0, OK: true,
			ReadBytes: int64PtrOf(3000), ScannedCount: intPtrOf(30), MatchedCount: intPtrOf(6),
			ReturnedCount: intPtrOf(6), Truncated: boolPtrOf(true), PushdownApplied: boolPtrOf(true)},
		{Index: 3, DurationMs: 5000, ExitCode: 1, ErrorCode: CodeFilterEvaluationTimeout, ErrorMessage: "budget"},
	}
	report := SummarizeCheckpoint5SearchCase(spec, runs)
	if report.Runs != 3 || report.OKRuns != 2 || report.FailedRuns != 1 || report.TimeoutRuns != 1 {
		t.Fatalf("run counts = %+v", report)
	}
	if report.Latency.Count != 3 {
		t.Fatalf("latency must include the failed run: %+v", report.Latency)
	}
	if *report.Latency.P50Ms != 300 || *report.Latency.MaxMs != 5000 {
		t.Fatalf("latency = %+v", report.Latency)
	}
	if report.ReadBytesMedian == nil || *report.ReadBytesMedian != 2000 {
		t.Fatalf("readBytes median = %v, want 2000 (mean of the two successful runs' middle values)", report.ReadBytesMedian)
	}
	if report.ReadBytesMin == nil || *report.ReadBytesMin != 1000 || report.ReadBytesMax == nil || *report.ReadBytesMax != 3000 {
		t.Fatalf("readBytes range = %v..%v", report.ReadBytesMin, report.ReadBytesMax)
	}
	if report.ScannedCountMedian == nil || *report.ScannedCountMedian != 20 {
		t.Fatalf("scannedCount median = %v", report.ScannedCountMedian)
	}
	if report.MatchedCountMedian == nil || *report.MatchedCountMedian != 4 {
		t.Fatalf("matched median = %v", report.MatchedCountMedian)
	}
	if report.PushdownApplied == nil || !*report.PushdownApplied || report.PushdownURL != "bench/seed/hot" {
		t.Fatalf("pushdown = %v / %q", report.PushdownApplied, report.PushdownURL)
	}
	if len(report.ErrorCodes) != 1 || report.ErrorCodes[0] != CodeFilterEvaluationTimeout {
		t.Fatalf("error codes = %v", report.ErrorCodes)
	}
	if len(report.Results) != 3 {
		t.Fatalf("per-run results = %d, want every run kept", len(report.Results))
	}
}

// TestSummarizeCheckpoint5SearchCaseNoSuccess 覆盖全部失败的用例。
func TestSummarizeCheckpoint5SearchCaseNoSuccess(t *testing.T) {
	spec := SearchCaseSpec{Label: "body-regex-scan", Filter: "reqB:/x/", AllowTimeout: true}
	runs := []Checkpoint5SearchRun{
		{Index: 1, DurationMs: 5100, ExitCode: 1, ErrorCode: CodeFilterEvaluationTimeout},
		{Index: 2, DurationMs: 5200, ExitCode: 1, ErrorCode: CodeFilterEvaluationTimeout},
	}
	report := SummarizeCheckpoint5SearchCase(spec, runs)
	if report.OKRuns != 0 || report.TimeoutRuns != 2 {
		t.Fatalf("report = %+v", report)
	}
	if report.ReadBytesMedian != nil || report.ScannedCountMedian != nil || report.PushdownApplied != nil {
		t.Fatalf("missing measurements must stay nil, not 0: %+v", report)
	}
	if report.Latency.Count != 2 {
		t.Fatalf("timed-out runs still have a duration: %+v", report.Latency)
	}
}

// TestSummarizeCheckpoint5DetailCase 覆盖 detail 聚合。
func TestSummarizeCheckpoint5DetailCase(t *testing.T) {
	spec := DetailCaseSpec{Label: "large-body", Path: "/bench/seed/detail/large", BodyBytes: 1 << 20}
	runs := []Checkpoint5DetailRun{
		{Index: 1, DurationMs: 50, ExitCode: 0, OK: true, State: "complete"},
		{Index: 2, DurationMs: 70, ExitCode: 0, OK: true, State: "complete"},
		{Index: 3, DurationMs: 90, ExitCode: 1, ErrorCode: "TRAFFIC_NOT_FOUND"},
	}
	report := SummarizeCheckpoint5DetailCase(spec, "abc", runs)
	if report.Runs != 3 || report.OKRuns != 2 || report.FailedRuns != 1 {
		t.Fatalf("counts = %+v", report)
	}
	if report.TrafficID != "abc" || report.BodyBytes != 1<<20 {
		t.Fatalf("identity = %+v", report)
	}
	if report.Latency.Count != 3 || *report.Latency.P95Ms != 90 {
		t.Fatalf("latency = %+v", report.Latency)
	}
	if len(report.ErrorCodes) != 1 || report.ErrorCodes[0] != "TRAFFIC_NOT_FOUND" {
		t.Fatalf("error codes = %v", report.ErrorCodes)
	}
}

// TestCheckpoint5MetricTrendClassifies 覆盖趋势分类边界。
func TestCheckpoint5MetricTrendClassifies(t *testing.T) {
	flat := make([]float64, 12)
	for index := range flat {
		flat[index] = 1000
	}
	if trend := Checkpoint5MetricTrend("whistle.rssBytes", flat); trend.Classification != "flat" ||
		trend.ChangePercent == nil || *trend.ChangePercent != 0 {
		t.Fatalf("flat trend = %+v", trend)
	}
	mild := []float64{1000, 1000, 1000, 1000, 1150, 1150, 1200, 1200, 1200, 1200, 1200, 1200}
	if trend := Checkpoint5MetricTrend("mild", mild); trend.Classification != "mild" {
		t.Fatalf("mild trend = %+v", trend)
	}
	drift := []float64{1000, 1000, 1000, 1000, 2000, 2000, 2000, 2000, 2000, 2000, 2000, 2000}
	if trend := Checkpoint5MetricTrend("drift", drift); trend.Classification != "drift" {
		t.Fatalf("drift trend = %+v", trend)
	}
	shrinking := []float64{1000, 1000, 1000, 1000, 500, 500, 500, 500, 500, 500, 500, 500}
	if trend := Checkpoint5MetricTrend("shrink", shrinking); trend.Classification != "drift" ||
		*trend.ChangePercent >= 0 {
		t.Fatalf("shrinking trend must also be a drift (negative change): %+v", trend)
	}
	if trend := Checkpoint5MetricTrend("short", []float64{1, 2, 3}); trend.Classification != "unknown" ||
		trend.Note == "" {
		t.Fatalf("short series = %+v", trend)
	}
	if trend := Checkpoint5MetricTrend("zero", []float64{0, 0, 0, 0, 0, 0}); trend.Classification != "unknown" ||
		trend.ChangePercent != nil {
		t.Fatalf("zero first median must not fabricate a percentage: %+v", trend)
	}
}

// TestAssessCheckpoint5SoakStability 覆盖结论分类与“只报告不设门槛”。
func TestAssessCheckpoint5SoakStability(t *testing.T) {
	empty := AssessCheckpoint5SoakStability(Checkpoint5SoakReport{})
	if empty.Verdict != "no-samples" {
		t.Fatalf("empty verdict = %q", empty.Verdict)
	}
	if len(empty.Criteria) == 0 {
		t.Fatal("criteria must be reported so the reader knows the rule")
	}
	stable := Checkpoint5SoakReport{Cycles: 12, Samples: soakSamples(12, 100, 0)}
	if verdict := AssessCheckpoint5SoakStability(stable).Verdict; verdict != "stable" {
		t.Fatalf("stable verdict = %q", verdict)
	}
	drifting := Checkpoint5SoakReport{Cycles: 12, Samples: soakSamples(12, 100, 50)}
	if verdict := AssessCheckpoint5SoakStability(drifting).Verdict; verdict != "drifting" {
		t.Fatalf("drifting verdict = %q", verdict)
	}
	failed := Checkpoint5SoakReport{Cycles: 12, CycleFailures: 1, Samples: soakSamples(12, 100, 0)}
	if verdict := AssessCheckpoint5SoakStability(failed).Verdict; verdict != "cycle-failures" {
		t.Fatalf("failed-cycle verdict = %q", verdict)
	}
	short := Checkpoint5SoakReport{Cycles: 3, Samples: soakSamples(3, 100, 0)}
	if verdict := AssessCheckpoint5SoakStability(short).Verdict; verdict != "inconclusive" {
		t.Fatalf("short verdict = %q", verdict)
	}
}

// soakSamples 构造 n 个线性增长的采样（step 为每步增量）。
func soakSamples(n int, base, step float64) []Checkpoint5SoakSample {
	samples := make([]Checkpoint5SoakSample, 0, n)
	for index := 0; index < n; index++ {
		whistleRSS := int64(base + step*float64(index))
		whistleFD := int(float64(40 + index%2))
		waitRSS := int64(1000 + index)
		waitFD := 30 + index%2
		goroutines := 20 + index%2
		samples = append(samples, Checkpoint5SoakSample{
			WhistleRSSBytes: &whistleRSS, WhistleFDs: &whistleFD,
			WaitRSSBytes: &waitRSS, WaitFDs: &waitFD, WaitGoroutines: &goroutines,
		})
	}
	return samples
}

// TestBuildCheckpoint5Comparison 覆盖对照计算与不可比情况。
func TestBuildCheckpoint5Comparison(t *testing.T) {
	background := ProcessCost{PID: 1, CPUPercentOneCore: floatPtrOf(2.0)}

	if unavailable := BuildCheckpoint5Comparison("", nil, "", &background, 3000); unavailable.Available {
		t.Fatalf("missing checkpoint 4 report must not be usable: %+v", unavailable)
	} else if unavailable.Note == "" {
		t.Fatal("the missing-comparison reason must be reported")
	}

	checkpoint4 := &Report{Scenarios: []ScenarioReport{
		{ID: ScenarioIdleBaseline, Whistle: ProcessCost{CPUPercentOneCore: floatPtrOf(0.13)}},
		{
			ID: ScenarioURLPushdown, RequestCacheSize: 3000,
			Noise:   NoiseReport{RatePerSecond: 20},
			Whistle: ProcessCost{CPUPercentOneCore: floatPtrOf(5.2), RSSSampleMaxBytes: int64PtrOf(1024)},
		},
	}}
	comparison := BuildCheckpoint5Comparison("cp4.json", checkpoint4, "", &background, 3000)
	if !comparison.Available || comparison.WaitSharePercent == nil {
		t.Fatalf("comparison = %+v", comparison)
	}
	if got := *comparison.WaitSharePercent; got < 3.19 || got > 3.21 {
		t.Fatalf("wait share = %f, want 3.2", got)
	}
	if len(comparison.Rows) != 2 {
		t.Fatalf("rows = %d", len(comparison.Rows))
	}

	mismatched := BuildCheckpoint5Comparison("cp4.json", checkpoint4, "", &background, 10000)
	if mismatched.WaitSharePercent != nil {
		t.Fatal("a reqCacheSize mismatch must not produce a wait share")
	}
	if mismatched.Note == "" {
		t.Fatal("the mismatch must be explained")
	}

	noPushdown := &Report{Scenarios: []ScenarioReport{{ID: ScenarioIdleBaseline}}}
	if result := BuildCheckpoint5Comparison("cp4.json", noPushdown, "", &background, 3000); result.WaitSharePercent != nil || result.Note == "" {
		t.Fatalf("missing url-pushdown = %+v", result)
	}

	noBackground := BuildCheckpoint5Comparison("cp4.json", checkpoint4, "", nil, 3000)
	if noBackground.WaitSharePercent != nil || noBackground.Note == "" {
		t.Fatalf("missing background cost = %+v", noBackground)
	}
}

// TestLoadCheckpoint4Report 覆盖对照文件的解码与 schema 校验。
func TestLoadCheckpoint4Report(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "checkpoint4.json")
	report := Report{
		SchemaVersion: ReportSchemaVersion,
		Kind:          ReportKind,
		Status:        StatusFull,
		Scenarios:     []ScenarioReport{{ID: ScenarioURLPushdown}},
	}
	data, err := MarshalReport(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := LoadCheckpoint4Report(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded == nil || len(loaded.Scenarios) != 1 {
		t.Fatalf("loaded = %+v", loaded)
	}
	if nilReport, err := LoadCheckpoint4Report(""); err != nil || nilReport != nil {
		t.Fatalf("empty path must load nothing: %v %v", nilReport, err)
	}
	broken := filepath.Join(directory, "broken.json")
	if err := os.WriteFile(broken, []byte(`{"schemaVersion": 99}`), 0o644); err != nil {
		t.Fatalf("write broken: %v", err)
	}
	if _, err := LoadCheckpoint4Report(broken); err == nil {
		t.Fatal("an unsupported schemaVersion must be rejected")
	}
}
