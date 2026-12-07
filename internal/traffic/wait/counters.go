package wait

import (
	"time"

	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/source"
)

// Counters 是观察入口自己累计的计数快照。
//
// 它是“本观察”的事实，不是 Session 全量流失率：轮次与请求数都只包含本观察实例发出的读取。字段覆盖
// ADR 0019 R32 要求写进观察者状态文件的轮询次数、读取字节、解码与求值耗时，以及是否下推。
type Counters struct {
	// Rounds 是已完成的轮询轮次（含只推进时间的轮次）。
	Rounds int64
	// Polls 是累计发出的 get-data 请求数（失败的尝试也算）。
	Polls int64
	// ReadBytes 是从 Whistle 读到的 JSON 实体字节数（含探针响应），不是线上流量体积。
	ReadBytes int64
	// PushedDown 表示本次观察是否向下推过 URL 条件。
	PushedDown bool
	// Decode 是记录解码（`capture.Normalize`）的累计耗时。
	Decode time.Duration
	// Eval 是过滤求值（状态机 Apply）的累计耗时。
	//
	// 求值发生在状态机里，本层只能测整段 Apply：它包含三值求值、填槽与终态判定，因此这是该耗时的
	// 上界，不冒充单条记录的纯求值时间。
	Eval time.Duration
}

// addPolls 累加一轮的请求数与读取字节（并发安全）。
func (o *Observation) addPolls(stats observe.RoundStats) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.counters.Polls += int64(stats.Polls)
	o.counters.ReadBytes += stats.ReadBytes
	if stats.PushedDown {
		o.counters.PushedDown = true
	}
}

// addDecode 累加解码耗时（并发安全）。
func (o *Observation) addDecode(used time.Duration) {
	if used <= 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.counters.Decode += used
}

// finishRound 记录一轮结束时的轮次、求值耗时、状态机快照与最近一次 source（并发安全）。
//
// 快照与 source 在这里缓存，而不是让调用方直接读状态机：状态机不是并发安全的，而 WP5 的观察者状态
// 文件会从另一个 goroutine 每 5 s 读一次。
func (o *Observation) finishRound(eval time.Duration, sourceDTO source.Source) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.counters.Rounds++
	if eval > 0 {
		o.counters.Eval += eval
	}
	o.snapshot = copySnapshot(o.state.Snapshot())
	o.source = copySource(sourceDTO)
	o.hasSource = true
}
