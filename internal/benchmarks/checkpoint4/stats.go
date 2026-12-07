package checkpoint4

import (
	"strings"
	"time"
)

// statsSample 是一次 `session stats` 调用的结果。
//
// 它是纯数据：采样循环（`//go:build benchmark`）只负责调用命令并分类，聚合与“失败/取消”口径放在
// 这里，默认测试套件就能覆盖边界。
//
// Canceled 与 Err 必须分开：场景窗口结束时 harness 会取消采样循环，在途的那次 `session stats`
// 会以进程被终止结束。那个错误不是命令缺陷，检查点 4 报告里每个场景各 1 次这样的“失败”就是因为
// 当时没有区分。只有真正失败（进程无法启动、非零退出、返回的不是可解码 envelope）才进 Failures。
type statsSample struct {
	// At 是这次采样的完成时刻。
	At time.Time
	// Data 是成功解码后的 data。
	Data statsOutput
	// Err 是失败原因；Sampled 为 true 时为空。
	Err error
	// Canceled 表示这次调用因为采样循环被取消而没有得到结果。
	Canceled bool
	// Sampled 表示成功解码了 data。
	Sampled bool
}

// statsOutput 是 `session stats` data 的子集。
//
// 只取 harness 需要的字段：Whistle 主进程的 PID/进程数/CPU/RSS 与 alive 观察者合计。其余字段
// （每个观察者条目、身份、incarnation）不影响性能口径，不在这里重复建模。
type statsOutput struct {
	SampledAt string `json:"sampledAt"`
	Whistle   struct {
		PID          int `json:"pid"`
		ProcessCount int `json:"processCount"`
		CPU          struct {
			CumulativeMs *int64   `json:"cumulativeMs"`
			Percent      *float64 `json:"percent"`
			WindowMs     int64    `json:"windowMs"`
		} `json:"cpu"`
		RSSBytes *int64 `json:"rssBytes"`
	} `json:"whistle"`
	Totals struct {
		AliveObservers int   `json:"aliveObservers"`
		Polls          int64 `json:"polls"`
		BytesRead      int64 `json:"bytesRead"`
		DecodeMs       int64 `json:"decodeMs"`
		EvalMs         int64 `json:"evalMs"`
		Candidates     int   `json:"candidates"`
		Targets        int   `json:"targets"`
		Delivered      int   `json:"delivered"`
	} `json:"totals"`
}

// statsFailureReasonLimit 是报告里保留的失败原因条数上限。
//
// 典型失败是同一个原因反复出现（例如每次都在同一阶段超时）；保留去重后的前几条既够定位，也不会让
// 报告被重复文本撑大。
const statsFailureReasonLimit = 3

// aggregateStatsSamples 把采样序列折算成公开的聚合。
//
// 规则：
//   - 只有 Sampled 的样本参与最大值与最后时间；
//   - Canceled 单独计数，不写失败原因，也不参与 Failures；
//   - 失败原因按文本去重后最多保留 statsFailureReasonLimit 条，空原因不伪造一条 "";
//   - 没有任何成功样本时所有最大值保持 null（“没测到”不是 0）。
func aggregateStatsSamples(samples []statsSample) StatsAggregate {
	aggregate := StatsAggregate{FailureReasons: []string{}}
	seenReasons := map[string]struct{}{}
	for _, sample := range samples {
		if !sample.Sampled {
			if sample.Canceled {
				aggregate.Canceled++
				continue
			}
			aggregate.Failures++
			if sample.Err != nil && len(aggregate.FailureReasons) < statsFailureReasonLimit {
				reason := compactReason(sample.Err.Error())
				if _, seen := seenReasons[reason]; !seen {
					seenReasons[reason] = struct{}{}
					aggregate.FailureReasons = append(aggregate.FailureReasons, reason)
				}
			}
			continue
		}
		aggregate.Samples++
		aggregate.LastSampledAt = sample.Data.SampledAt
		if sample.Data.Whistle.ProcessCount > 0 {
			value := sample.Data.Whistle.ProcessCount
			if aggregate.MaxProcessCount == nil || value > *aggregate.MaxProcessCount {
				aggregate.MaxProcessCount = &value
			}
		}
		if sample.Data.Whistle.CPU.CumulativeMs != nil {
			value := *sample.Data.Whistle.CPU.CumulativeMs
			if aggregate.MaxCPUCumulativeMs == nil || value > *aggregate.MaxCPUCumulativeMs {
				aggregate.MaxCPUCumulativeMs = &value
			}
		}
		if sample.Data.Whistle.CPU.Percent != nil {
			value := *sample.Data.Whistle.CPU.Percent
			if aggregate.MaxCPUPercentOneCore == nil || value > *aggregate.MaxCPUPercentOneCore {
				aggregate.MaxCPUPercentOneCore = &value
			}
		}
		if sample.Data.Whistle.RSSBytes != nil {
			value := *sample.Data.Whistle.RSSBytes
			if aggregate.MaxRSSBytes == nil || value > *aggregate.MaxRSSBytes {
				aggregate.MaxRSSBytes = &value
			}
		}
		aggregate.ObserverTotals = &ObserverTotals{
			AliveObservers: sample.Data.Totals.AliveObservers,
			Polls:          sample.Data.Totals.Polls,
			BytesRead:      sample.Data.Totals.BytesRead,
			DecodeMs:       sample.Data.Totals.DecodeMs,
			EvalMs:         sample.Data.Totals.EvalMs,
			Candidates:     sample.Data.Totals.Candidates,
			Targets:        sample.Data.Totals.Targets,
			Delivered:      sample.Data.Totals.Delivered,
		}
	}
	return aggregate
}

// total 返回采样调用的总次数（成功 + 失败 + 被取消）。
func (a StatsAggregate) total() int { return a.Samples + a.Failures + a.Canceled }

// compactReason 把一条错误文本压成适合报告的一行。
//
// 命令输出与 stderr 可能带换行；报告用一行表格展示，换行会让 Markdown 表格错位。这里只折叠空白，
// 不截断内容：失败原因本身就是复核依据，截断可能刚好丢掉错误码。
func compactReason(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
