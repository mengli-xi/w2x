package checkpoint4

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCheckpoint5TemplateReportShape 覆盖模板 JSON 的形状与“不伪造数值”。
func TestCheckpoint5TemplateReportShape(t *testing.T) {
	options, err := (Checkpoint5Options{PlanOnly: true, Today: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	report := BuildCheckpoint5TemplateReport(options)
	if report.SchemaVersion != Checkpoint5ReportSchemaVersion || report.Kind != Checkpoint5ReportKind {
		t.Fatalf("identity = %+v", report)
	}
	if report.Status != StatusTemplate {
		t.Fatalf("status = %q", report.Status)
	}
	if len(report.Scenarios) != 6 {
		t.Fatalf("scenarios = %d", len(report.Scenarios))
	}
	data, err := MarshalCheckpoint5Report(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{
		"schemaVersion", "kind", "status", "startedAt", "finishedAt", "environment",
		"parameters", "scenarios", "comparison", "invariants", "findings", "limitations",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("report JSON is missing %q", key)
		}
	}
	parameters := decoded["parameters"].(map[string]any)
	if parameters["soakDurationSeconds"].(float64) != DefaultCheckpoint5SoakDuration.Seconds() {
		t.Fatalf("soakDurationSeconds = %v", parameters["soakDurationSeconds"])
	}
	if parameters["bodyRegexBytes"].(float64) != float64(DefaultCheckpoint5BodyRegexBytes) {
		t.Fatalf("bodyRegexBytes = %v", parameters["bodyRegexBytes"])
	}
	scenarios := decoded["scenarios"].([]any)
	first := scenarios[0].(map[string]any)
	if first["measured"].(bool) {
		t.Fatal("template scenarios must not claim to be measured")
	}
	whistle := first["whistle"].(map[string]any)
	if whistle["cpuPercentOneCore"] != nil || whistle["rssSampleMaxBytes"] != nil {
		t.Fatalf("template metrics must be null, not 0: %v", whistle)
	}
	searches := scenarios[1].(map[string]any)["searches"].([]any)
	for _, item := range searches {
		search := item.(map[string]any)
		for _, key := range []string{"runs", "okRuns", "failedRuns", "timeoutRuns"} {
			if search[key].(float64) != 0 {
				t.Fatalf("template search counts must stay 0 (fields exist but are not measurements): %v", search)
			}
		}
		if search["latency"].(map[string]any)["count"].(float64) != 0 {
			t.Fatalf("template latency count = %v", search["latency"])
		}
	}
}

// TestCheckpoint5TemplateMarkdown 覆盖模板 Markdown 的章节、跑法与占位符。
func TestCheckpoint5TemplateMarkdown(t *testing.T) {
	options, err := (Checkpoint5Options{PlanOnly: true}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	text := string(MarshalCheckpoint5Markdown(BuildCheckpoint5TemplateReport(options)))
	for _, section := range []string{
		"# 检查点 5", "## 怎么跑", "## 口径", "## 环境", "## 结果",
		"### 背景流量（无 wait）", "### 与检查点 4 的对照", "### search 延迟与读取量", "### detail 延迟", "### soak",
		"## 场景详情", "## 不变量（硬门槛）", "## 发现", "## 限制",
	} {
		if !strings.Contains(text, section) {
			t.Fatalf("markdown is missing %q", section)
		}
	}
	// 一条完整命令 + 一条冒烟命令都必须能直接复制执行。
	for _, want := range []string{
		"go run -tags benchmark ./scripts/benchmark/checkpoint5",
		"-checkpoint4 docs/notes/benchmarks/checkpoint4-2026-11-07.json",
		"-smoke",
		"go run -tags benchmark ./scripts/benchmark/checkpoint5 -plan",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("markdown is missing the run command fragment %q", want)
		}
	}
	if !strings.Contains(text, "模板（template") {
		t.Fatal("template status must be explicit")
	}
	// 配置值（正文字节数、时长）允许出现；测量值必须全是“—”。
	if strings.Contains(text, "0.00%") || strings.Contains(text, " 0 B |") {
		t.Fatalf("template must not fabricate metric values:\n%s", text)
	}
	if strings.Contains(text, "轮次：0") {
		t.Fatalf("template must not present 0 soak cycles as a measurement:\n%s", text)
	}
}

// TestCheckpoint5MarkdownRendersResults 覆盖正式结果的表格与 soak 段落。
func TestCheckpoint5MarkdownRendersResults(t *testing.T) {
	cpu := 5.2
	rss := int64(200 << 20)
	report := Checkpoint5Report{
		SchemaVersion: Checkpoint5ReportSchemaVersion,
		Kind:          Checkpoint5ReportKind,
		Status:        StatusFull,
		Parameters: Checkpoint5Parameters{
			SearchRuns: 3, DetailRuns: 2,
			SoakDurationSeconds: 1800, SoakCycleSeconds: 10, SoakSampleIntervalSeconds: 60,
			BodyRegexBytes: 3 << 20, LargeBodyBytes: 1 << 20,
			NoiseRatePerSecond: 20,
		},
		Comparison: Checkpoint5Comparison{
			Source: "checkpoint4.json", Available: true,
			Rows: []Checkpoint5ComparisonRow{{
				Scenario: ScenarioURLPushdown, WhistleCPUPercent: floatPtrOf(5.2),
				WhistleRSSBytes: int64PtrOf(200 << 20), NoisePerSecond: 20,
				Note: "same noise rate/method/path prefix and reqCacheSize as background-only",
			}},
			WaitSharePercent:      floatPtrOf(2.2),
			BackgroundOnlyPercent: floatPtrOf(3.0),
			Note:                  "wait share = url-pushdown − background-only",
		},
		Scenarios: []Checkpoint5ScenarioReport{{
			ID: Scenario5BackgroundOnly, Title: "background", Description: "d", Expected: "e",
			Status: "ok", Measured: true, RequestCacheSize: 3000, DurationMs: 60000,
			Noise: NoiseReport{RatePerSecond: 20, Requests: 1000, BackendRequests: 1000},
			Whistle: ProcessCost{
				PID: 2, CPUPercentOneCore: floatPtrOf(3.0), RSSSampleMaxBytes: &rss,
			},
			GetData: GetDataReport{WhistleSideDelta: 0, CounterAvailable: true},
		}, {
			ID: Scenario5Search3000, Title: "search", Description: "d", Expected: "e",
			Status: "ok", Measured: true, RequestCacheSize: 3000, DurationMs: 12000,
			Noise: NoiseReport{RatePerSecond: 20, Requests: 100, BackendRequests: 100},
			Whistle: ProcessCost{
				PID: 1, CPUPercentOneCore: &cpu, RSSSampleMaxBytes: &rss,
			},
			Searches: []Checkpoint5SearchCase{{
				Label: "url-pushdown", Filter: "bench/seed/hot", ExpectPushdown: true,
				Runs: 3, OKRuns: 3, PushdownApplied: boolPtrOf(true), PushdownURL: "bench/seed/hot",
				Latency:         LatencyReport{Count: 3, P50Ms: floatPtrOf(120), P95Ms: floatPtrOf(150), MaxMs: floatPtrOf(150)},
				ReadBytesMedian: int64PtrOf(48213), ReadBytesMin: int64PtrOf(40000), ReadBytesMax: int64PtrOf(50000),
				ScannedCountMedian: intPtrOf(6), MatchedCountMedian: intPtrOf(6),
				ReturnedCountMedian: intPtrOf(6), ErrorCodes: []string{},
			}},
		}, {
			ID: Scenario5Soak, Title: "soak", Description: "d", Expected: "e",
			Status: "ok", Measured: true, RequestCacheSize: 3000, DurationMs: 1800000,
			Soak: &Checkpoint5SoakReport{
				Cycles: 180, DeliveredCycles: 180, CancelledCycles: 180,
				Samples: []Checkpoint5SoakSample{{
					At: "2026-11-10T00:01:00.000Z", ElapsedSeconds: 60,
					WhistleRSSBytes: int64PtrOf(100 << 20), WhistleFDs: intPtrOf(40),
					WaitRSSBytes: int64PtrOf(20 << 20), WaitFDs: intPtrOf(30),
					WaitGoroutines: intPtrOf(20), StatsOK: true,
				}},
				Stability: Checkpoint5SoakStability{
					Criteria: checkpoint5StabilityCriteria(),
					Metrics: []Checkpoint5SoakMetricTrend{{
						Metric: "whistle.rssBytes", Samples: 30,
						FirstMedian: floatPtrOf(100 << 20), LastMedian: floatPtrOf(101 << 20),
						ChangePercent: floatPtrOf(1), Classification: "flat",
					}},
					Verdict: "stable",
				},
			},
		}},
		Invariants: []Invariant{{ID: InvariantNoGetDataWithoutWaits, Status: InvariantStatusPass, Evidence: "0"}},
	}
	text := string(MarshalCheckpoint5Markdown(report))
	for _, want := range []string{
		"| background-only | 3.00% |", "| url-pushdown | 5.20% |",
		"一个 wait 自身的 Whistle CPU 份额", "+2.20 个百分点",
		"| search-cache-3000 | url-pushdown |", "120.0 / 150.0 / 150.0",
		"48213", "soak-wait-cycles", "stable（所有指标 flat）", "180",
		"| whistle.rssBytes |", "| 1 | 60s |",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("markdown is missing %q:\n%s", want, text)
		}
	}
}

// TestMarshalCheckpoint5ReportNormalizesEmptyCollections 覆盖空集合形状稳定。
func TestMarshalCheckpoint5ReportNormalizesEmptyCollections(t *testing.T) {
	data, err := MarshalCheckpoint5Report(Checkpoint5Report{Status: StatusTemplate})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded struct {
		Scenarios   []any `json:"scenarios"`
		Invariants  []any `json:"invariants"`
		Findings    []any `json:"findings"`
		Limitations []any `json:"limitations"`
		Comparison  struct {
			Rows []any `json:"rows"`
		} `json:"comparison"`
		Parameters struct {
			ScenarioFilter []any `json:"scenarioFilter"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Scenarios == nil || decoded.Invariants == nil || decoded.Findings == nil ||
		decoded.Limitations == nil || decoded.Comparison.Rows == nil || decoded.Parameters.ScenarioFilter == nil {
		t.Fatalf("nil slices must be normalized to empty arrays: %s", data)
	}
}

// TestWriteCheckpoint5Plan 覆盖 `-plan` 写出 JSON 与 Markdown。
func TestWriteCheckpoint5Plan(t *testing.T) {
	directory := t.TempDir()
	options, err := (Checkpoint5Options{
		PlanOnly:     true,
		OutPath:      filepath.Join(directory, "checkpoint5-pending.json"),
		MarkdownPath: filepath.Join(directory, "checkpoint5.md"),
	}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	if err := WriteCheckpoint5Plan(options); err != nil {
		t.Fatalf("WriteCheckpoint5Plan: %v", err)
	}
	data, err := os.ReadFile(options.OutPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.HasSuffix(string(data), "\n") {
		t.Fatal("report must end with a newline")
	}
	var report Checkpoint5Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Status != StatusTemplate || len(report.Scenarios) != 6 {
		t.Fatalf("report = %+v", report)
	}
	markdown, err := os.ReadFile(options.MarkdownPath)
	if err != nil {
		t.Fatalf("read markdown: %v", err)
	}
	if !strings.Contains(string(markdown), "# 检查点 5 性能报告") {
		t.Fatalf("markdown is not the checkpoint 5 report:\n%s", markdown)
	}
}

// TestCheckpoint5WritingIsAtomicOverwrite 覆盖原子写：再次写入不留半份文件。
func TestCheckpoint5WritingIsAtomicOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint5.json")
	if err := WriteCheckpoint5Report(path, Checkpoint5Report{Status: StatusTemplate}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := WriteCheckpoint5Report(path, Checkpoint5Report{Status: StatusFull, Findings: []Finding{}}); err != nil {
		t.Fatalf("second write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var report Checkpoint5Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if report.Status != StatusFull {
		t.Fatalf("status = %q", report.Status)
	}
	if err := WriteCheckpoint5Report("", Checkpoint5Report{}); err == nil {
		t.Fatal("an empty report path must be rejected")
	}
}

// TestEvaluateCheckpoint5Invariants 覆盖检查点 5 的三条硬门槛分支。
func TestEvaluateCheckpoint5Invariants(t *testing.T) {
	cleanup := CleanupReport{SessionKillOK: true, IdentityVerified: true}

	passing := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5BackgroundOnly, RequiresZeroGetData: true,
		GetDataCounterAvailable: true, GetDataDelta: 0, Cleanup: cleanup,
	})
	if len(passing) != 2 || passing[0].Status != InvariantStatusPass ||
		passing[0].ID != InvariantNoGetDataWithoutWaits {
		t.Fatalf("background-only invariants = %+v", passing)
	}
	if passing[1].Status != InvariantStatusPass || passing[1].ID != InvariantNoResidualProcessOrTempFile {
		t.Fatalf("cleanup invariant = %+v", passing[1])
	}

	nonzero := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5BackgroundOnly, RequiresZeroGetData: true,
		GetDataCounterAvailable: true, GetDataDelta: 3, Cleanup: cleanup,
	})
	if nonzero[0].Status != InvariantStatusFail {
		t.Fatalf("a non-zero get-data delta must fail: %+v", nonzero[0])
	}
	unavailable := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5BackgroundOnly, RequiresZeroGetData: true,
		GetDataCounterAvailable: false, Cleanup: cleanup,
	})
	if unavailable[0].Status != InvariantStatusFail {
		t.Fatalf("an unreadable counter must fail, not pass: %+v", unavailable[0])
	}

	exitCode := 1
	withWaits := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5Soak, HasWaits: true, Cleanup: cleanup,
		Waits: []WaitCleanupFact{
			{Label: "cycle-1", Exited: true, Reaped: true, ExitCode: &exitCode},
			{Label: "cycle-2", Exited: true, Reaped: true, ExitCode: &exitCode},
		},
	})
	if len(withWaits) != 2 || withWaits[0].Status != InvariantStatusPass {
		t.Fatalf("clean soak cycles = %+v", withWaits)
	}
	leaked := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5Soak, HasWaits: true, Cleanup: cleanup,
		Waits: []WaitCleanupFact{
			{Label: "cycle-7", Exited: true, Reaped: true, ExitCode: &exitCode,
				RemainingStateFiles: []string{"runtime/observers/x/abc.json"}},
		},
	})
	if leaked[0].Status != InvariantStatusFail || !strings.Contains(leaked[0].Evidence, "cycle-7") {
		t.Fatalf("a leaked state file must fail: %+v", leaked[0])
	}
	notReaped := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5Soak, HasWaits: true, Cleanup: cleanup,
		Waits: []WaitCleanupFact{{Label: "cycle-1", Exited: true}},
	})
	if notReaped[0].Status != InvariantStatusFail {
		t.Fatalf("an unreaped wait must fail: %+v", notReaped[0])
	}
	noWaitStarted := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5Soak, HasWaits: true, Cleanup: cleanup,
	})
	if noWaitStarted[0].Status != InvariantStatusFail {
		t.Fatalf("a soak that started no wait must fail: %+v", noWaitStarted[0])
	}
	badCleanup := EvaluateCheckpoint5Invariants(Checkpoint5ScenarioFacts{
		ID: Scenario5Search3000,
		Cleanup: CleanupReport{
			SessionKillOK: true, IdentityVerified: true,
			ResidualArtifacts: []string{"/tmp/x"},
		},
	})
	if badCleanup[len(badCleanup)-1].Status != InvariantStatusFail {
		t.Fatalf("residual artifacts must fail the cleanup invariant: %+v", badCleanup)
	}
}
