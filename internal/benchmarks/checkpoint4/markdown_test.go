package checkpoint4

import (
	"strings"
	"testing"
	"time"
)

// TestMarshalMarkdownTemplateHasNoFabricatedNumbers 覆盖模板报告：章节齐全、数值列是占位符。
func TestMarshalMarkdownTemplateHasNoFabricatedNumbers(t *testing.T) {
	options, err := (Options{PlanOnly: true, Today: time.Now()}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	report := BuildTemplateReport(options)
	text := string(MarshalMarkdown(report))
	for _, section := range []string{
		"# 检查点 4", "## 怎么跑", "## 口径", "## 环境", "## 结果",
		"### 与 C7 基线对比", "## 场景详情", "## 不变量（硬门槛）", "## 发现", "## 限制",
	} {
		if !strings.Contains(text, section) {
			t.Fatalf("markdown is missing %q", section)
		}
	}
	if !strings.Contains(text, "0.38%–0.45%") {
		t.Fatal("markdown must state the C7 baseline")
	}
	if !strings.Contains(text, "模板（template") {
		t.Fatal("template status must be explicit")
	}
	if strings.Contains(text, "0.00%") || strings.Contains(text, " B |") {
		t.Fatalf("template must not fabricate metric values:\n%s", text)
	}
}

// TestMarshalMarkdownRendersWaits 覆盖正式结果的表格与 wait 详情。
func TestMarshalMarkdownRendersWaits(t *testing.T) {
	cpu := 0.5
	rss := int64(1024)
	polls := int64(12)
	report := Report{
		Status: StatusFull,
		Scenarios: []ScenarioReport{{
			ID: "url-pushdown", Title: "url", Description: "d", Expected: "e", Status: "ok", Measured: true,
			RequestCacheSize: 3000, DurationMs: 60000,
			Whistle: ProcessCost{PID: 42, CPUPercentOneCore: &cpu, RSSSampleMaxBytes: &rss},
			Noise:   NoiseReport{RatePerSecond: 20, Requests: 100},
			Waits: []WaitReport{{
				Label: "url", Filter: "bench/target", PID: 43, Ready: true, Items: 1,
				ExpectedItems: 1, ExitCode: intPtr(0), Reaped: true,
				Counters: &ObserverCounters{Polls: polls, BytesRead: 2048},
				Latency:  LatencyReport{Count: 1, P50Ms: &cpu, P95Ms: &cpu, MaxMs: &cpu},
				Summary:  &SummaryReport{Matched: true, Reason: "matched", RequestedCount: 1, MatchedCount: 1},
			}},
		}},
		Invariants: []Invariant{{ID: InvariantNoGetDataWithoutWaits, Status: InvariantStatusPass, Evidence: "0"}},
	}
	text := string(MarshalMarkdown(report))
	for _, want := range []string{"| url-pushdown | url |", "0.50%", "1024 B", "p50/p95/max", "matched=true"} {
		if !strings.Contains(text, want) {
			t.Fatalf("markdown is missing %q:\n%s", want, text)
		}
	}
}

// intPtr 返回 int 指针。
func intPtr(value int) *int { return &value }
