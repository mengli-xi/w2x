package checkpoint4

import (
	"errors"
	"strings"
	"testing"
)

// TestAggregateStatsSamplesSeparatesCanceledAndFailures 覆盖“被场景结束取消”与真正失败的分流。
//
// 检查点 4 的报告曾把两者混成一个失败计数，复核者无法判断是命令缺陷还是 harness 自己的收尾。这个
// 用例锁住分开口径：取消不写失败原因，也不计入 Failures。
func TestAggregateStatsSamplesSeparatesCanceledAndFailures(t *testing.T) {
	success := statsSample{Sampled: true}
	success.Data.Whistle.ProcessCount = 3
	success.Data.Whistle.CPU.CumulativeMs = int64PtrOf(100)
	success.Data.Whistle.CPU.Percent = floatPtrOf(4.5)
	success.Data.Whistle.RSSBytes = int64PtrOf(1000)
	success.Data.Totals.AliveObservers = 1
	success.Data.Totals.Polls = 7
	later := statsSample{Sampled: true}
	later.Data.Whistle.ProcessCount = 4
	later.Data.Totals.AliveObservers = 1
	later.Data.Totals.Polls = 9
	aggregate := aggregateStatsSamples([]statsSample{
		success,
		later,
		{Canceled: true, Err: errors.New("signal: killed")},
		{Err: errors.New("checkpoint4: session stats failed (exit 1, code SESSION_STATS_UNAVAILABLE): boom")},
		{Err: errors.New("checkpoint4: session stats failed (exit 1, code SESSION_STATS_UNAVAILABLE): boom")},
	})
	if aggregate.Samples != 2 {
		t.Fatalf("samples = %d, want 2", aggregate.Samples)
	}
	if aggregate.Canceled != 1 {
		t.Fatalf("canceled = %d, want 1", aggregate.Canceled)
	}
	if aggregate.Failures != 2 {
		t.Fatalf("failures = %d, want 2", aggregate.Failures)
	}
	if len(aggregate.FailureReasons) != 1 {
		t.Fatalf("failure reasons must be de-duplicated: %v", aggregate.FailureReasons)
	}
	if !strings.Contains(aggregate.FailureReasons[0], "SESSION_STATS_UNAVAILABLE") {
		t.Fatalf("failure reason = %q", aggregate.FailureReasons[0])
	}
	if aggregate.MaxCPUPercentOneCore == nil || *aggregate.MaxCPUPercentOneCore != 4.5 {
		t.Fatalf("max cpu = %v", aggregate.MaxCPUPercentOneCore)
	}
	if aggregate.MaxProcessCount == nil || *aggregate.MaxProcessCount != 4 {
		t.Fatalf("max process count must take the maximum: %v", aggregate.MaxProcessCount)
	}
	if aggregate.ObserverTotals == nil || aggregate.ObserverTotals.Polls != 9 {
		t.Fatalf("observer totals = %+v", aggregate.ObserverTotals)
	}
	if aggregate.total() != 5 {
		t.Fatalf("total = %d, want 5", aggregate.total())
	}
}

// TestAggregateStatsSamplesKeepsReasonLimit 覆盖失败原因上限与空原因处理。
func TestAggregateStatsSamplesKeepsReasonLimit(t *testing.T) {
	samples := make([]statsSample, 0, 6)
	for _, message := range []string{"first", "second", "third", "fourth"} {
		samples = append(samples, statsSample{Err: errors.New(message)})
	}
	samples = append(samples, statsSample{}) // 没有错误的失败：不能伪造一条空原因
	aggregate := aggregateStatsSamples(samples)
	if aggregate.Failures != 5 {
		t.Fatalf("failures = %d", aggregate.Failures)
	}
	if len(aggregate.FailureReasons) != statsFailureReasonLimit {
		t.Fatalf("failure reasons = %v", aggregate.FailureReasons)
	}
	for _, reason := range aggregate.FailureReasons {
		if reason == "" {
			t.Fatalf("empty failure reason leaked into the report: %v", aggregate.FailureReasons)
		}
	}
	if aggregate.MaxProcessCount != nil || aggregate.MaxRSSBytes != nil {
		t.Fatal("no successful sample must mean null maxima, not 0")
	}
}

// TestAggregateStatsSamplesEmpty 覆盖没有任何样本。
func TestAggregateStatsSamplesEmpty(t *testing.T) {
	aggregate := aggregateStatsSamples(nil)
	if aggregate.Samples != 0 || aggregate.Failures != 0 || aggregate.Canceled != 0 {
		t.Fatalf("aggregate = %+v", aggregate)
	}
	if aggregate.FailureReasons == nil {
		t.Fatal("failureReasons must be an empty array, not null")
	}
}
