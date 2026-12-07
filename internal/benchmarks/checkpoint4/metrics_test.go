package checkpoint4

import (
	"testing"
	"time"

	"w2x/internal/whistle/proc"
)

// TestCPUPercentOneCoreUsesCumulativeDelta 覆盖 CPU 口径：累计差 / 实际窗口，单核 100%。
//
// 230ms / 60s ≈ 0.383%，与 benchmarks/RESULTS.md 的 0.38% 口径一致；不能按整机多核归一。
func TestCPUPercentOneCoreUsesCumulativeDelta(t *testing.T) {
	percent, ok := CPUPercentOneCore(230, 60*time.Second)
	if !ok {
		t.Fatal("CPUPercentOneCore rejected a valid window")
	}
	if percent < 0.383 || percent > 0.384 {
		t.Fatalf("percent = %v, want about 0.383", percent)
	}
	if _, ok := CPUPercentOneCore(1, 0); ok {
		t.Fatal("zero window must not produce a percentage")
	}
	if _, ok := CPUPercentOneCore(-1, time.Second); ok {
		t.Fatal("negative cumulative delta must not produce a percentage")
	}
}

// TestSummarizeProcessSkipsMissingSamples 覆盖采样缺口的处理。
//
// 缺口的采样不能当成 0；CPU 只由首末在场采样计算，RSS 最大值只统计在场采样。
func TestSummarizeProcessSkipsMissingSamples(t *testing.T) {
	start := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	samples := []ProcSample{
		{At: start, PID: 42, Present: true, CPUMs: 1000, RSSBytes: 10 << 20},
		{At: start.Add(1 * time.Second), PID: 42, Present: false},
		{At: start.Add(2 * time.Second), PID: 42, Present: true, CPUMs: 1200, RSSBytes: 12 << 20},
	}
	cost := SummarizeProcess(samples, 42)
	if cost.Samples != 2 || cost.MissingSamples != 1 {
		t.Fatalf("cost = %+v", cost)
	}
	if cost.WindowMs != 2000 {
		t.Fatalf("window = %d, want 2000", cost.WindowMs)
	}
	if cost.CPUCumulativeDeltaMs == nil || *cost.CPUCumulativeDeltaMs != 200 {
		t.Fatalf("cpu delta = %v", cost.CPUCumulativeDeltaMs)
	}
	if cost.CPUPercentOneCore == nil || *cost.CPUPercentOneCore != 10 {
		t.Fatalf("cpu percent = %v, want 10", cost.CPUPercentOneCore)
	}
	if cost.RSSSampleMaxBytes == nil || *cost.RSSSampleMaxBytes != 12<<20 {
		t.Fatalf("rss max = %v", cost.RSSSampleMaxBytes)
	}
	if cost.Note == "" {
		t.Fatal("sampled maximum must be documented in the note")
	}
}

// TestSummarizeProcessNeverObserved 覆盖完全没有采到进程的情况：指标必须是 null，不是 0。
func TestSummarizeProcessNeverObserved(t *testing.T) {
	cost := SummarizeProcess(nil, 42)
	if cost.Samples != 0 || cost.CPUPercentOneCore != nil || cost.RSSSampleMaxBytes != nil ||
		cost.CPUCumulativeDeltaMs != nil {
		t.Fatalf("cost = %+v", cost)
	}
	if cost.Note == "" {
		t.Fatal("a never-observed process must be explained")
	}
}

// TestSummarizeProcessRejectsBackwardsCPU 覆盖累计 CPU 回退（PID 复用）：不报负百分比。
func TestSummarizeProcessRejectsBackwardsCPU(t *testing.T) {
	start := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	samples := []ProcSample{
		{At: start, PID: 42, Present: true, CPUMs: 2000, RSSBytes: 1},
		{At: start.Add(time.Second), PID: 42, Present: true, CPUMs: 1000, RSSBytes: 1},
	}
	cost := SummarizeProcess(samples, 42)
	if cost.CPUPercentOneCore != nil || cost.CPUCumulativeDeltaMs != nil {
		t.Fatalf("backwards CPU produced a measurement: %+v", cost)
	}
}

// TestPercentileNearestRank 覆盖分位数的 nearest-rank 语义。
func TestPercentileNearestRank(t *testing.T) {
	values := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	cases := map[float64]float64{0.5: 5, 0.95: 10, 1: 10, 0.01: 1, 0.2: 2}
	for p, want := range cases {
		got, ok := Percentile(values, p)
		if !ok || got != want {
			t.Fatalf("Percentile(%v) = %v,%v want %v", p, got, ok, want)
		}
	}
	if _, ok := Percentile(nil, 0.5); ok {
		t.Fatal("empty sample must not produce a percentile")
	}
}

// TestLatencyReport 覆盖延迟聚合与未关联 item 计数。
func TestLatencyReport(t *testing.T) {
	var samples LatencySamples
	for _, delay := range []time.Duration{10, 20, 30, 40, 100} {
		samples.Add(delay * time.Millisecond)
	}
	samples.AddUnmatched()
	report := samples.Report()
	if report.Count != 5 || report.UnmatchedItems != 1 {
		t.Fatalf("report = %+v", report)
	}
	if report.P50Ms == nil || *report.P50Ms != 30 {
		t.Fatalf("p50 = %v", report.P50Ms)
	}
	if report.P95Ms == nil || *report.P95Ms != 100 {
		t.Fatalf("p95 = %v", report.P95Ms)
	}
	if report.MinMs == nil || *report.MinMs != 10 || report.MaxMs == nil || *report.MaxMs != 100 {
		t.Fatalf("min/max = %+v", report)
	}
}

// TestCountProcessTree 覆盖 PPID 树计数（与 session stats 的 processCount 同口径）。
func TestCountProcessTree(t *testing.T) {
	rows := []proc.ProcessRow{
		{PID: 10, PPID: 1},
		{PID: 11, PPID: 10},
		{PID: 12, PPID: 10},
		{PID: 13, PPID: 11},
		{PID: 99, PPID: 1},
	}
	if got := CountProcessTree(rows, 10); got != 4 {
		t.Fatalf("count = %d, want 4", got)
	}
	if got := CountProcessTree(rows, 99); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
	if got := CountProcessTree(rows, 4242); got != 0 {
		t.Fatalf("missing root count = %d, want 0", got)
	}
}
