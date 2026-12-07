// Package checkpoint4 是检查点 4（`traffic wait`）性能 harness 的可测试核心。
//
// 职责边界：
//   - 指标口径与聚合（CPU 单核百分比、RSS 采样最大值、延迟分位数、进程树计数），纯函数、不读时钟、
//     不启动进程；
//   - 报告 schema 与 JSON 序列化，形状固定、可逐字段审查；
//   - 场景定义与环境变量覆盖（时长、噪声速率、场景筛选、冒烟模式）；
//   - 不变量判定：把“一次场景运行的事实”折算成 pass/fail 证据，单测可以构造任意边界。
//
// 真实进程编排（`session new`、`traffic wait`、`session stats`、`/bin/ps` 采样、真实 Whistle、本机
// HTTP fixture）在同包的 harness_*.go 里，只在 `scripts/benchmark/checkpoint4` 的入口被调用；它们不
// 参与 `make check` 的默认用例，所以本包的核心判定可以完全离线测试。
package checkpoint4

import (
	"math"
	"sort"
	"time"

	"w2x/internal/whistle/proc"
)

// ProcSample 是一次进程表采样里某个 PID 的事实。
//
// Present=false 表示该次采样没有看到这个 PID（进程已退出或 `ps` 在两次采样之间漏掉了它）。缺失
// 不能被当成“CPU 为 0、RSS 为 0”：CPU 百分比只由首末两次在场的采样相减得到，RSS 最大值也只统计
// 在场采样。
type ProcSample struct {
	// At 是这次采样完成的时间。
	At time.Time
	// PID 是目标进程 ID。
	PID int
	// Present 表示这次采样是否看到该 PID。
	Present bool
	// CPUMs 是进程启动以来的累计 CPU 时间（毫秒）。
	CPUMs int64
	// RSSBytes 是常驻内存（ps 的 rss × 1024）。
	RSSBytes int64
}

// ProcessCost 是一个进程在测量窗口内的资源事实。
//
// CPU 只用累计 CPU 时间差除以首末采样之间的实际时长，单核满载记作 100%（与
// benchmarks/RESULTS.md 的口径一致）。RSS 是采样最大值，不是连续监测的精确峰值，字段名里带
// SampleMax 提醒读者这一点。
type ProcessCost struct {
	// PID 是目标进程 ID。
	PID int `json:"pid"`
	// Samples 是目标进程在场的采样次数。
	Samples int `json:"samples"`
	// MissingSamples 是目标进程不在场的采样次数；非零说明窗口内有过断档。
	MissingSamples int `json:"missingSamples"`
	// WindowMs 是首末两次在场采样之间的实际毫秒数。
	WindowMs int64 `json:"windowMs"`
	// CPUCumulativeDeltaMs 是末次减首次的累计 CPU 时间（毫秒）。
	CPUCumulativeDeltaMs *int64 `json:"cpuCumulativeDeltaMs"`
	// CPUPercentOneCore 是 (累计差 / WindowMs) × 100。
	CPUPercentOneCore *float64 `json:"cpuPercentOneCore"`
	// RSSSampleMaxBytes 是在场采样的 RSS 最大值。
	RSSSampleMaxBytes *int64 `json:"rssSampleMaxBytes"`
	// Note 说明口径限制（例如采样最大值、断档）。
	Note string `json:"note,omitempty"`
}

// SummarizeProcess 把一个 PID 的采样序列折算成 ProcessCost。
//
// 规则：
//   - 只有 Present 的采样参与 CPU 与 RSS；首末在场采样相同（窗口为零）时不报 CPU 百分比；
//   - 累计 CPU 回退（PID 复用、采样器错误）时不报 CPU，而不是报一个负数；
//   - 完全没有在场采样时所有指标为 nil，调用方必须把它当成“没有测量”，不能当成零成本。
func SummarizeProcess(samples []ProcSample, pid int) ProcessCost {
	cost := ProcessCost{PID: pid}
	var first, last *ProcSample
	for index := range samples {
		sample := samples[index]
		if sample.PID != pid {
			continue
		}
		if !sample.Present {
			cost.MissingSamples++
			continue
		}
		cost.Samples++
		if first == nil {
			first = &samples[index]
		}
		last = &samples[index]
		if cost.RSSSampleMaxBytes == nil || sample.RSSBytes > *cost.RSSSampleMaxBytes {
			value := sample.RSSBytes
			cost.RSSSampleMaxBytes = &value
		}
	}
	if first == nil || last == nil {
		cost.Note = "process was never observed in the sampling window"
		return cost
	}
	window := last.At.Sub(first.At)
	cost.WindowMs = window.Milliseconds()
	delta := last.CPUMs - first.CPUMs
	if delta >= 0 {
		cost.CPUCumulativeDeltaMs = &delta
		if percent, ok := CPUPercentOneCore(delta, window); ok {
			cost.CPUPercentOneCore = &percent
		}
	} else if cost.Samples > 1 {
		cost.Note = "cumulative CPU time went backwards; likely PID reuse, percentage omitted"
	}
	if cost.MissingSamples > 0 {
		cost.Note = joinNote(cost.Note, "the process was absent in some samples; CPU delta may cross a gap")
	}
	cost.Note = joinNote(cost.Note, "RSS is a sampled maximum, not a continuous peak")
	return cost
}

// CPUPercentOneCore 把累计 CPU 时间差折算成单核百分比。
//
// 与 benchmarks/RESULTS.md 相同：`delta / window × 100`，单核满载 100%，多线程可超过 100。窗口
// 非正或累计差为负时 ok=false，避免用 0 或负数冒充测量结果。
func CPUPercentOneCore(deltaMs int64, window time.Duration) (float64, bool) {
	if window <= 0 || deltaMs < 0 {
		return 0, false
	}
	return float64(deltaMs) / float64(window.Milliseconds()) * 100, true
}

// LatencyReport 是一组“目标请求发出到 wait 输出 traffic item”的延迟事实。
//
// 分位数采用 nearest-rank（升序第 ceil(p×n) 个），样本很少时也一定有值；这是工程描述，不是 SLA
// 承诺。UnmatchedItems 记录在等待输出里出现、但找不到对应发送记录的结果条数（例如同一 URL 的
// 噪声被误命中），它不会被静默丢弃。
type LatencyReport struct {
	Count          int      `json:"count"`
	UnmatchedItems int      `json:"unmatchedItems"`
	MinMs          *float64 `json:"minMs"`
	P50Ms          *float64 `json:"p50Ms"`
	P95Ms          *float64 `json:"p95Ms"`
	MaxMs          *float64 `json:"maxMs"`
}

// LatencySamples 累积目标请求延迟（毫秒）。
type LatencySamples struct {
	values    []float64
	unmatched int
}

// Add 记录一次成功关联的延迟。
func (l *LatencySamples) Add(delay time.Duration) {
	if delay < 0 {
		return
	}
	l.values = append(l.values, float64(delay)/float64(time.Millisecond))
}

// AddUnmatched 记录一条找不到发送记录的结果 item。
func (l *LatencySamples) AddUnmatched() { l.unmatched++ }

// Report 返回聚合后的延迟报告。
func (l *LatencySamples) Report() LatencyReport {
	report := LatencyReport{Count: len(l.values), UnmatchedItems: l.unmatched}
	if len(l.values) == 0 {
		return report
	}
	sorted := append([]float64(nil), l.values...)
	sort.Float64s(sorted)
	minimum := sorted[0]
	maximum := sorted[len(sorted)-1]
	p50, _ := Percentile(sorted, 0.50)
	p95, _ := Percentile(sorted, 0.95)
	report.MinMs = &minimum
	report.P50Ms = &p50
	report.P95Ms = &p95
	report.MaxMs = &maximum
	return report
}

// Percentile 返回升序样本的 nearest-rank 分位值。
//
// p 在 (0,1] 内；空样本或非法 p 返回 ok=false。nearest-rank 不会对相邻样本做插值，因此结果一定
// 是真实观测到的延迟之一，适合样本很少的 harness 报告。
func Percentile(sorted []float64, p float64) (float64, bool) {
	if len(sorted) == 0 || p <= 0 || p > 1 {
		return 0, false
	}
	rank := int(math.Ceil(p * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1], true
}

// CountProcessTree 返回 root 自身加上全部子孙进程的数量。
//
// 只按 PPID 树计数（与 `session stats` 的 `processCount` 同口径）；root 不在 snapshot 里时返回 0。
// 环状 PPID 数据（不应出现）由 visited 集合截断，避免死循环。
func CountProcessTree(rows []proc.ProcessRow, root int) int {
	if root <= 0 {
		return 0
	}
	children := make(map[int][]int, len(rows))
	rootPresent := false
	for _, row := range rows {
		if row.PID == root {
			rootPresent = true
		}
		children[row.PPID] = append(children[row.PPID], row.PID)
	}
	if !rootPresent {
		return 0
	}
	visited := map[int]struct{}{root: {}}
	queue := []int{root}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, child := range children[current] {
			if _, seen := visited[child]; seen {
				continue
			}
			visited[child] = struct{}{}
			queue = append(queue, child)
		}
	}
	return len(visited)
}

// FindProcessRow 在 snapshot 里查找 PID；不在时 ok=false。
func FindProcessRow(rows []proc.ProcessRow, pid int) (proc.ProcessRow, bool) {
	for _, row := range rows {
		if row.PID == pid {
			return row, true
		}
	}
	return proc.ProcessRow{}, false
}

// joinNote 追加一条说明，保持已有内容在前。
func joinNote(existing, extra string) string {
	if existing == "" {
		return extra
	}
	if extra == "" {
		return existing
	}
	return existing + "; " + extra
}
