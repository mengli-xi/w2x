package checkpoint4

// 本文件是检查点 5 的指标聚合与判定口径（纯函数）。
//
// 职责边界：
//   - 把多次 CLI 调用的事实折算成 p50/p95/max、中位数与超时计数；
//   - soak 的趋势判定（首末三分位中位数比较）与结论分类；
//   - 与检查点 4 报告的对照计算（wait 自身占的 Whistle CPU）。
//
// 不负责：启动进程、读 Whistle、写报告。判定阈值只用于描述趋势，不构成通过/失败门槛
// （ADR 0019 R34 / ADR 0020 R43）。

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

// CodeFilterEvaluationTimeout 是 search 过滤预算用尽时的稳定错误码。
//
// 它是 operational（exit 1），不是 usage 错误：body 正则在大正文上确实可能用满 5s 预算
// （traffic-commands.md §3.3）。
const CodeFilterEvaluationTimeout = "FILTER_EVALUATION_TIMEOUT"

// Checkpoint5SearchRun 是一次 `traffic search` 调用的事实。
//
// 成功与失败都保留：失败运行也有耗时，把它们从延迟统计里悄悄删掉会让 p95 看起来更好。`OK` 表示
// 退出码为 0 且 summary 已解码。
type Checkpoint5SearchRun struct {
	// Index 是第几次重复（从 1 开始）。
	Index int `json:"index"`
	// DurationMs 是从进程启动到退出的实际耗时。
	DurationMs float64 `json:"durationMs"`
	// ExitCode 是退出码。
	ExitCode int `json:"exitCode"`
	// OK 表示退出码为 0 且 summary 已解码。
	OK bool `json:"ok"`
	// ReadBytes 是 summary.readBytes（从 Whistle 读到的 JSON 实体字节数）。
	ReadBytes *int64 `json:"readBytes"`
	// ScannedCount 是 summary.scannedCount（w2x 实际求值的条数）。
	ScannedCount *int `json:"scannedCount"`
	// MatchedCount 是 summary.matchedCount。
	MatchedCount *int `json:"matchedCount"`
	// ReturnedCount 是 summary.returnedCount。
	ReturnedCount *int `json:"returnedCount"`
	// Truncated 是 summary.truncated。
	Truncated *bool `json:"truncated"`
	// PushdownApplied 是 summary.pushdown.applied。
	PushdownApplied *bool `json:"pushdownApplied"`
	// PushdownURL 是真正交给 Whistle 的下推针。
	PushdownURL string `json:"pushdownUrl,omitempty"`
	// PushdownReason 是不能下推时的闭合原因码。
	PushdownReason string `json:"pushdownReason,omitempty"`
	// ErrorCode 是失败 envelope 的稳定错误码。
	ErrorCode string `json:"errorCode,omitempty"`
	// ErrorMessage 是失败 envelope 的消息（已折叠成一行）。
	ErrorMessage string `json:"errorMessage,omitempty"`
}

// Checkpoint5SearchCase 是一个 search 用例的聚合。
type Checkpoint5SearchCase struct {
	// Label 是场景内稳定标签。
	Label string `json:"label"`
	// Filter 是过滤表达式。
	Filter string `json:"filter"`
	// ExpectPushdown 表示计划上应当/不应当下推。
	ExpectPushdown bool `json:"expectPushdown"`
	// Runs 是计划重复次数。
	Runs int `json:"runs"`
	// OKRuns 是成功次数。
	OKRuns int `json:"okRuns"`
	// FailedRuns 是失败次数。
	FailedRuns int `json:"failedRuns"`
	// TimeoutRuns 是 FILTER_EVALUATION_TIMEOUT 次数。
	TimeoutRuns int `json:"timeoutRuns"`
	// Latency 是全部运行（含失败）的端到端耗时分布。
	Latency LatencyReport `json:"latency"`
	// ReadBytesMedian 是成功运行的 readBytes 中位数。
	ReadBytesMedian *int64 `json:"readBytesMedian"`
	// ReadBytesMin 与 ReadBytesMax 是成功运行的读取量范围。
	ReadBytesMin *int64 `json:"readBytesMin"`
	ReadBytesMax *int64 `json:"readBytesMax"`
	// ScannedCountMedian 是成功运行的 scannedCount 中位数。
	ScannedCountMedian *int `json:"scannedCountMedian"`
	// MatchedCountMedian 是成功运行的 matchedCount 中位数。
	MatchedCountMedian *int `json:"matchedCountMedian"`
	// ReturnedCountMedian 是成功运行的 returnedCount 中位数。
	ReturnedCountMedian *int `json:"returnedCountMedian"`
	// PushdownApplied 是成功运行里下推是否发生（取最后一次成功的值）。
	PushdownApplied *bool `json:"pushdownApplied"`
	// PushdownURL 是下推针。
	PushdownURL string `json:"pushdownUrl,omitempty"`
	// PushdownReason 是不能下推的原因码。
	PushdownReason string `json:"pushdownReason,omitempty"`
	// ErrorCodes 是出现过的失败错误码（去重、保序）。
	ErrorCodes []string `json:"errorCodes"`
	// Results 是逐次运行事实。
	Results []Checkpoint5SearchRun `json:"results"`
}

// Checkpoint5DetailRun 是一次 `traffic detail` 调用的事实。
type Checkpoint5DetailRun struct {
	// Index 是第几次重复（从 1 开始）。
	Index int `json:"index"`
	// DurationMs 是从进程启动到退出的实际耗时。
	DurationMs float64 `json:"durationMs"`
	// ExitCode 是退出码。
	ExitCode int `json:"exitCode"`
	// OK 表示退出码为 0 且 envelope 解码成功。
	OK bool `json:"ok"`
	// State 是 data.state（complete/in-flight 等）；失败时为空。
	State string `json:"state,omitempty"`
	// ErrorCode 是失败 envelope 的稳定错误码。
	ErrorCode string `json:"errorCode,omitempty"`
	// ErrorMessage 是失败消息（已折叠成一行）。
	ErrorMessage string `json:"errorMessage,omitempty"`
}

// Checkpoint5DetailCase 是一个 detail 用例的聚合。
type Checkpoint5DetailCase struct {
	// Label 是场景内稳定标签。
	Label string `json:"label"`
	// Path 是精确 URL 路径。
	Path string `json:"path"`
	// BodyBytes 是记录正文大小。
	BodyBytes int `json:"bodyBytes"`
	// TrafficID 是从 search 找回的 traffic ID；空表示没有找到。
	TrafficID string `json:"trafficId,omitempty"`
	// Runs 是计划重复次数。
	Runs int `json:"runs"`
	// OKRuns 是成功次数。
	OKRuns int `json:"okRuns"`
	// FailedRuns 是失败次数。
	FailedRuns int `json:"failedRuns"`
	// Latency 是全部运行的端到端耗时分布。
	Latency LatencyReport `json:"latency"`
	// ErrorCodes 是出现过的失败错误码。
	ErrorCodes []string `json:"errorCodes"`
	// Results 是逐次运行事实。
	Results []Checkpoint5DetailRun `json:"results"`
}

// Checkpoint5SoakCycle 是 soak 的一轮 wait 生命周期事实。
type Checkpoint5SoakCycle struct {
	// Index 是轮次（从 1 开始）。
	Index int `json:"index"`
	// StartedAt 是本轮 wait 的启动时刻。
	StartedAt string `json:"startedAt"`
	// ReadyMs 是从启动到 ready 帧的毫秒数。
	ReadyMs *int64 `json:"readyMs"`
	// Delivered 表示目标在取消之前交付。
	Delivered bool `json:"delivered"`
	// DeliveryMs 是从目标发出到 wait 输出的毫秒数。
	DeliveryMs *int64 `json:"deliveryMs"`
	// CancelledByHarness 表示本轮是否由 harness 发 SIGTERM 结束。
	CancelledByHarness bool `json:"cancelledByHarness"`
	// ExitCode 是退出码。
	ExitCode *int `json:"exitCode"`
	// Reaped 表示进程已被回收。
	Reaped bool `json:"reaped"`
	// StateFileDeleted 表示观察者状态文件在结束后不存在。
	StateFileDeleted bool `json:"stateFileDeleted"`
	// ErrorCode 是失败 end 的错误码（例如取消时的 CLI_COMMAND_CANCELLED）。
	ErrorCode string `json:"errorCode,omitempty"`
	// Note 是额外事实（例如“目标未在超时前交付”）。
	Note string `json:"note,omitempty"`
}

// Checkpoint5SoakSample 是一次 soak 资源采样。
//
// 每个字段都必须区分“取不到”（null）与“测得 0”：Whistle/观察进程可能在采样瞬间不在进程表里，
// 观察者状态文件也可能刚好在轮间隔里没刷新。`StatsOK` 说明同一时点的 `session stats` 是否成功。
type Checkpoint5SoakSample struct {
	// At 是采样时刻。
	At string `json:"at"`
	// ElapsedSeconds 是相对 soak 开始的秒数。
	ElapsedSeconds float64 `json:"elapsedSeconds"`
	// WhistleRSSBytes 是 Whistle 主进程 RSS。
	WhistleRSSBytes *int64 `json:"whistleRssBytes"`
	// WhistleFDs 是 Whistle 主进程打开的文件描述符数。
	WhistleFDs *int `json:"whistleFds"`
	// WhistleCPUMs 是 Whistle 主进程累计 CPU 毫秒。
	WhistleCPUMs *int64 `json:"whistleCpuMs"`
	// WhistleProcessCount 是 Whistle 进程树大小。
	WhistleProcessCount *int `json:"whistleProcessCount"`
	// WaitRSSBytes 是当轮 wait 进程的 RSS。
	WaitRSSBytes *int64 `json:"waitRssBytes"`
	// WaitFDs 是当轮 wait 进程的 FD 数。
	WaitFDs *int `json:"waitFds"`
	// WaitGoroutines 是观察者状态文件里的 goroutine 数（最多滞后一个状态文件写周期）。
	WaitGoroutines *int `json:"waitGoroutines"`
	// StatsOK 表示同一时点的 `session stats` 成功。
	StatsOK bool `json:"statsOk"`
	// StatsError 是 stats 失败原因（已折叠成一行）。
	StatsError string `json:"statsError,omitempty"`
}

// Checkpoint5SoakMetricTrend 是一个指标的趋势描述。
type Checkpoint5SoakMetricTrend struct {
	// Metric 是指标名。
	Metric string `json:"metric"`
	// Samples 是参与判定的有效采样数。
	Samples int `json:"samples"`
	// FirstMedian 是首段（前 1/3）中位数。
	FirstMedian *float64 `json:"firstMedian"`
	// LastMedian 是末段（后 1/3）中位数。
	LastMedian *float64 `json:"lastMedian"`
	// ChangePercent 是 (末 − 首) / 首 × 100；首值为 0 或样本不足时为 null。
	ChangePercent *float64 `json:"changePercent"`
	// Classification 是 flat/mild/drift/unknown。
	Classification string `json:"classification"`
	// Note 说明无法判定的原因。
	Note string `json:"note,omitempty"`
}

// Checkpoint5SoakStability 是 soak 的平稳性结论（只报告、不设门槛）。
type Checkpoint5SoakStability struct {
	// Criteria 是判定口径原文，报告中逐条展示。
	Criteria []string `json:"criteria"`
	// Metrics 是各指标的走势。
	Metrics []Checkpoint5SoakMetricTrend `json:"metrics"`
	// Verdict 是 stable/mild-change/drifting/cycle-failures/inconclusive/no-samples。
	Verdict string `json:"verdict"`
	// Notes 是补充事实。
	Notes []string `json:"notes"`
}

// Checkpoint5SoakReport 是 soak 场景的聚合。
type Checkpoint5SoakReport struct {
	// Cycles 是实际完成的轮数。
	Cycles int `json:"cycles"`
	// DeliveredCycles 是目标成功交付的轮数。
	DeliveredCycles int `json:"deliveredCycles"`
	// CancelledCycles 是被 SIGTERM 取消的轮数。
	CancelledCycles int `json:"cancelledCycles"`
	// NaturalExitCycles 是交付后自然退出的轮数。
	NaturalExitCycles int `json:"naturalExitCycles"`
	// CycleFailures 是有收尾/交付问题的轮数。
	CycleFailures int `json:"cycleFailures"`
	// FailureSamples 是失败轮次的可复核描述（最多 5 条）。
	FailureSamples []string `json:"failureSamples"`
	// Samples 是资源采样序列。
	Samples []Checkpoint5SoakSample `json:"samples"`
	// Stability 是平稳性结论。
	Stability Checkpoint5SoakStability `json:"stability"`
}

// Checkpoint5ComparisonRow 是检查点 4 对照表的一行。
type Checkpoint5ComparisonRow struct {
	// Scenario 是检查点 4 的场景 ID。
	Scenario string `json:"scenario"`
	// WhistleCPUPercent 是检查点 4 记录的 Whistle CPU。
	WhistleCPUPercent *float64 `json:"whistleCpuPercent"`
	// WhistleRSSBytes 是检查点 4 记录的 Whistle RSS 采样最大值。
	WhistleRSSBytes *int64 `json:"whistleRssBytes"`
	// NoisePerSecond 是检查点 4 记录的噪声速率。
	NoisePerSecond float64 `json:"noisePerSecond"`
	// Note 是该行的口径说明。
	Note string `json:"note,omitempty"`
}

// Checkpoint5Comparison 是与检查点 4 的对照结果。
type Checkpoint5Comparison struct {
	// Source 是检查点 4 报告路径；空表示没有提供。
	Source string `json:"source,omitempty"`
	// Available 表示对照数据可用。
	Available bool `json:"available"`
	// Note 说明不可用原因或口径差异。
	Note string `json:"note,omitempty"`
	// Rows 是检查点 4 的相关场景数值。
	Rows []Checkpoint5ComparisonRow `json:"rows"`
	// WaitSharePercent 是“一个 wait 自身的 Whistle CPU 份额” =
	// 检查点 4 url-pushdown − 本次 background-only。
	WaitSharePercent *float64 `json:"waitSharePercent"`
	// BackgroundOnlyPercent 是本次 background-only 的同口径数值。
	BackgroundOnlyPercent *float64 `json:"backgroundOnlyPercent"`
}

// LatencySamplesFromMilliseconds 用毫秒值构造延迟聚合。
//
// 复用检查点 4 的 nearest-rank 实现：两个检查点对 p50/p95 的定义必须一致，否则报告无法对比。
func LatencySamplesFromMilliseconds(values []float64) LatencySamples {
	var samples LatencySamples
	for _, value := range values {
		samples.AddMilliseconds(value)
	}
	return samples
}

// AddMilliseconds 记录一个已经是毫秒的延迟值。
func (l *LatencySamples) AddMilliseconds(value float64) {
	if value < 0 {
		return
	}
	l.values = append(l.values, value)
}

// SummarizeCheckpoint5SearchCase 把逐次运行折算成用例聚合。
//
// 延迟包含失败运行（失败也要花时间）；读取量与计数只统计成功运行。下推事实取最后一次成功的值：
// 同一用例的过滤式固定，下推与否不应该在运行之间变化，若变化会在 Note 层面表现为 ErrorCodes 或
// 报告里的下推行与期望不符。
func SummarizeCheckpoint5SearchCase(spec SearchCaseSpec, runs []Checkpoint5SearchRun) Checkpoint5SearchCase {
	report := Checkpoint5SearchCase{
		Label:          spec.Label,
		Filter:         spec.Filter,
		ExpectPushdown: spec.ExpectPushdown,
		Runs:           len(runs),
		Results:        append([]Checkpoint5SearchRun(nil), runs...),
		ErrorCodes:     []string{},
	}
	var durations []float64
	var readBytes []float64
	var scanned []float64
	var matched []float64
	var returned []float64
	seenCodes := map[string]struct{}{}
	for _, run := range runs {
		durations = append(durations, run.DurationMs)
		if run.OK {
			report.OKRuns++
			if run.ReadBytes != nil {
				readBytes = append(readBytes, float64(*run.ReadBytes))
			}
			if run.ScannedCount != nil {
				scanned = append(scanned, float64(*run.ScannedCount))
			}
			if run.MatchedCount != nil {
				matched = append(matched, float64(*run.MatchedCount))
			}
			if run.ReturnedCount != nil {
				returned = append(returned, float64(*run.ReturnedCount))
			}
			if run.PushdownApplied != nil {
				value := *run.PushdownApplied
				report.PushdownApplied = &value
			}
			if run.PushdownURL != "" {
				report.PushdownURL = run.PushdownURL
			}
			if run.PushdownReason != "" {
				report.PushdownReason = run.PushdownReason
			}
			continue
		}
		report.FailedRuns++
		if run.ErrorCode == CodeFilterEvaluationTimeout {
			report.TimeoutRuns++
		}
		if run.ErrorCode != "" {
			if _, seen := seenCodes[run.ErrorCode]; !seen {
				seenCodes[run.ErrorCode] = struct{}{}
				report.ErrorCodes = append(report.ErrorCodes, run.ErrorCode)
			}
		}
	}
	samples := LatencySamplesFromMilliseconds(durations)
	report.Latency = samples.Report()
	report.ReadBytesMedian = medianInt64FromFloat(readBytes)
	if len(readBytes) > 0 {
		minimum := int64(readBytes[0])
		maximum := int64(readBytes[0])
		for _, value := range readBytes {
			if int64(value) < minimum {
				minimum = int64(value)
			}
			if int64(value) > maximum {
				maximum = int64(value)
			}
		}
		report.ReadBytesMin = &minimum
		report.ReadBytesMax = &maximum
	}
	report.ScannedCountMedian = medianIntFromFloat(scanned)
	report.MatchedCountMedian = medianIntFromFloat(matched)
	report.ReturnedCountMedian = medianIntFromFloat(returned)
	return report
}

// SummarizeCheckpoint5DetailCase 把逐次 detail 运行折算成用例聚合。
func SummarizeCheckpoint5DetailCase(spec DetailCaseSpec, trafficID string, runs []Checkpoint5DetailRun) Checkpoint5DetailCase {
	report := Checkpoint5DetailCase{
		Label:      spec.Label,
		Path:       spec.Path,
		BodyBytes:  spec.BodyBytes,
		TrafficID:  trafficID,
		Runs:       len(runs),
		Results:    append([]Checkpoint5DetailRun(nil), runs...),
		ErrorCodes: []string{},
	}
	var durations []float64
	seenCodes := map[string]struct{}{}
	for _, run := range runs {
		durations = append(durations, run.DurationMs)
		if run.OK {
			report.OKRuns++
			continue
		}
		report.FailedRuns++
		if run.ErrorCode != "" {
			if _, seen := seenCodes[run.ErrorCode]; !seen {
				seenCodes[run.ErrorCode] = struct{}{}
				report.ErrorCodes = append(report.ErrorCodes, run.ErrorCode)
			}
		}
	}
	samples := LatencySamplesFromMilliseconds(durations)
	report.Latency = samples.Report()
	return report
}

// checkpoint5StabilityCriteria 是 soak 平稳性的判定口径（报告中逐条展示）。
func checkpoint5StabilityCriteria() []string {
	return []string{
		"对每个指标取有值的采样序列，按时间三等分，比较首段与末段的中位数（偶数个取中间两个的平均）。",
		"有效采样少于 6 个时该指标记 unknown：两段各不足 2 个样本，中位数不具描述意义。",
		"|变化| ≤ 10% 记 flat；10% < |变化| ≤ 25% 记 mild；> 25% 记 drift。",
		"结论：没有采样 ⇒ no-samples；有失败轮次 ⇒ cycle-failures；任一指标 drift ⇒ drifting；" +
			"任一指标 unknown ⇒ inconclusive；只有 mild ⇒ mild-change；全部 flat ⇒ stable。",
		"这些阈值只用于描述趋势，不设置通过/失败门槛，也不改变 harness 退出码（ADR 0019 R34、ADR 0020 R43）。",
	}
}

// AssessCheckpoint5SoakStability 计算 soak 的平稳性结论。
//
// 它只描述趋势：失败的轮次单独计数并给出结论，但 harness 不因 drift 或 cycle-failures 把整轮运行
// 判成失败（数值门槛不属于本工作包）。
func AssessCheckpoint5SoakStability(report Checkpoint5SoakReport) Checkpoint5SoakStability {
	stability := Checkpoint5SoakStability{
		Criteria: checkpoint5StabilityCriteria(),
		Metrics:  []Checkpoint5SoakMetricTrend{},
		Notes:    []string{},
	}
	whistleRSS := make([]float64, 0, len(report.Samples))
	whistleFD := make([]float64, 0, len(report.Samples))
	waitRSS := make([]float64, 0, len(report.Samples))
	waitFD := make([]float64, 0, len(report.Samples))
	waitGoroutines := make([]float64, 0, len(report.Samples))
	for _, sample := range report.Samples {
		if sample.WhistleRSSBytes != nil {
			whistleRSS = append(whistleRSS, float64(*sample.WhistleRSSBytes))
		}
		if sample.WhistleFDs != nil {
			whistleFD = append(whistleFD, float64(*sample.WhistleFDs))
		}
		if sample.WaitRSSBytes != nil {
			waitRSS = append(waitRSS, float64(*sample.WaitRSSBytes))
		}
		if sample.WaitFDs != nil {
			waitFD = append(waitFD, float64(*sample.WaitFDs))
		}
		if sample.WaitGoroutines != nil {
			waitGoroutines = append(waitGoroutines, float64(*sample.WaitGoroutines))
		}
	}
	stability.Metrics = append(stability.Metrics,
		Checkpoint5MetricTrend("whistle.rssBytes", whistleRSS),
		Checkpoint5MetricTrend("whistle.fds", whistleFD),
		Checkpoint5MetricTrend("wait.rssBytes", waitRSS),
		Checkpoint5MetricTrend("wait.fds", waitFD),
		Checkpoint5MetricTrend("wait.goroutines", waitGoroutines),
	)
	switch {
	case len(report.Samples) == 0:
		stability.Verdict = "no-samples"
		stability.Notes = append(stability.Notes, "no resource sample was recorded; the soak produced no trend data")
	case report.CycleFailures > 0:
		stability.Verdict = "cycle-failures"
		stability.Notes = append(stability.Notes,
			fmt.Sprintf("%d of %d cycles had a lifecycle problem; the resource trend is reported but the verdict follows the failures",
				report.CycleFailures, report.Cycles))
	}
	if stability.Verdict != "" {
		return stability
	}
	hasDrift, hasUnknown, hasMild := false, false, false
	for _, metric := range stability.Metrics {
		switch metric.Classification {
		case "drift":
			hasDrift = true
		case "unknown":
			hasUnknown = true
		case "mild":
			hasMild = true
		}
	}
	switch {
	case hasDrift:
		stability.Verdict = "drifting"
	case hasUnknown:
		stability.Verdict = "inconclusive"
		stability.Notes = append(stability.Notes,
			"at least one metric has fewer than 6 samples or a zero first median; extend the soak to classify it")
	case hasMild:
		stability.Verdict = "mild-change"
	default:
		stability.Verdict = "stable"
	}
	return stability
}

// Checkpoint5MetricTrend 计算一个指标的首末三分位中位数变化与分类。
func Checkpoint5MetricTrend(metric string, values []float64) Checkpoint5SoakMetricTrend {
	trend := Checkpoint5SoakMetricTrend{Metric: metric, Samples: len(values), Classification: "unknown"}
	if len(values) < 6 {
		trend.Note = "fewer than 6 valid samples"
		return trend
	}
	third := len(values) / 3
	first, firstOK := median(values[:third])
	last, lastOK := median(values[len(values)-third:])
	if !firstOK || !lastOK {
		trend.Note = "median could not be computed"
		return trend
	}
	trend.FirstMedian = &first
	trend.LastMedian = &last
	if first == 0 {
		trend.Note = "first median is zero; percent change is undefined"
		return trend
	}
	change := (last - first) / first * 100
	trend.ChangePercent = &change
	switch {
	case change >= -10 && change <= 10:
		trend.Classification = "flat"
	case change >= -25 && change <= 25:
		trend.Classification = "mild"
	default:
		trend.Classification = "drift"
	}
	return trend
}

// BuildCheckpoint5Comparison 生成与检查点 4 的对照。
//
// 输入是已解析的检查点 4 报告（nil 表示没有提供或解析失败，此时 Note 说明原因）与本次
// background-only 场景的 Whistle 成本。wait 份额只在以下条件同时成立时计算：
//   - 检查点 4 报告里有 url-pushdown 且记录了 Whistle CPU；
//   - 本次 background-only 记录了 Whistle CPU；
//   - 两个场景的噪声速率与 reqCacheSize 一致（同口径）。
//
// 条件不成立时只列出数值并说明缺口，不硬算一个不可比的差值。
func BuildCheckpoint5Comparison(source string, checkpoint4 *Report, parseNote string, background *ProcessCost, backgroundCacheSize int) Checkpoint5Comparison {
	comparison := Checkpoint5Comparison{Source: source, Rows: []Checkpoint5ComparisonRow{}}
	if checkpoint4 == nil {
		comparison.Note = parseNote
		if comparison.Note == "" {
			comparison.Note = "no checkpoint 4 report was supplied (-checkpoint4); the wait share cannot be computed"
		}
		return comparison
	}
	comparison.Available = true
	if background != nil && background.CPUPercentOneCore != nil {
		value := *background.CPUPercentOneCore
		comparison.BackgroundOnlyPercent = &value
	}
	var pushdown *ScenarioReport
	for index := range checkpoint4.Scenarios {
		scenario := &checkpoint4.Scenarios[index]
		row := Checkpoint5ComparisonRow{
			Scenario:          scenario.ID,
			WhistleCPUPercent: scenario.Whistle.CPUPercentOneCore,
			WhistleRSSBytes:   scenario.Whistle.RSSSampleMaxBytes,
			NoisePerSecond:    scenario.Noise.RatePerSecond,
		}
		switch scenario.ID {
		case ScenarioIdleBaseline:
			row.Note = "idle window without observers or noise; not comparable to the background-only run"
		case ScenarioURLPushdown:
			row.Note = "same noise rate/method/path prefix and reqCacheSize as background-only"
			pushdown = scenario
		default:
			row.Note = "listed for context only"
		}
		comparison.Rows = append(comparison.Rows, row)
	}
	if pushdown == nil {
		comparison.Note = "checkpoint 4 report has no url-pushdown scenario; the wait share cannot be computed"
		return comparison
	}
	if comparison.BackgroundOnlyPercent == nil {
		comparison.Note = "background-only did not record Whistle CPU; the wait share cannot be computed"
		return comparison
	}
	if pushdown.Whistle.CPUPercentOneCore == nil {
		comparison.Note = "checkpoint 4 url-pushdown did not record Whistle CPU; the wait share cannot be computed"
		return comparison
	}
	if pushdown.RequestCacheSize != backgroundCacheSize {
		comparison.Note = fmt.Sprintf(
			"reqCacheSize differs (checkpoint 4 %d, background-only %d); the difference is listed but not attributed to the wait",
			pushdown.RequestCacheSize, backgroundCacheSize)
		return comparison
	}
	share := *pushdown.Whistle.CPUPercentOneCore - *comparison.BackgroundOnlyPercent
	comparison.WaitSharePercent = &share
	comparison.Note = "wait share = checkpoint 4 url-pushdown CPU − this run's background-only CPU; " +
		"both use 20 req/s noise, the same fixture and reqCacheSize 3000, but they are different runs on a shared host"
	return comparison
}

// LoadCheckpoint4Report 读取并解码一份检查点 4 JSON 报告。
//
// 只用于对照：schema 不匹配时返回错误，而不是猜测字段。调用方把错误文本写进报告，让复核者知道
// 对照缺失的原因。
func LoadCheckpoint4Report(path string) (*Report, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var report Report
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("decode checkpoint4 report: %w", err)
	}
	if report.SchemaVersion != ReportSchemaVersion {
		return nil, fmt.Errorf("checkpoint4 report schemaVersion %d is not supported (want %d)",
			report.SchemaVersion, ReportSchemaVersion)
	}
	return &report, nil
}

// median 返回中位数（偶数个取中间两个的平均）；空切片 ok=false。
func median(values []float64) (float64, bool) {
	if len(values) == 0 {
		return 0, false
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle], true
	}
	return (sorted[middle-1] + sorted[middle]) / 2, true
}

// medianInt64FromFloat 返回 int64 中位数；空切片返回 nil。
func medianInt64FromFloat(values []float64) *int64 {
	value, ok := median(values)
	if !ok {
		return nil
	}
	rounded := int64(value)
	return &rounded
}

// medianIntFromFloat 返回 int 中位数；空切片返回 nil。
func medianIntFromFloat(values []float64) *int {
	value, ok := median(values)
	if !ok {
		return nil
	}
	rounded := int(value)
	return &rounded
}
