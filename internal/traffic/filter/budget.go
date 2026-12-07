package filter

import "time"

// EvaluationBudget 计量一次命令调用里「过滤器真正用于求值」的累计时间。
//
// 职责边界：
//   - 只累计求值时间。调用方在读取 Whistle、JSON 解码、规范化与投影上花的时间不经过这里，
//     因此慢 I/O 不会消耗求值预算（ADR 0018 R26 的 5 s 是正则/子串求值预算）。
//   - 不决定预算值，也不启动计时器或 goroutine。预算值由调用方给出，`Filter.EvaluateWithBudget`
//     在「即将求值一个字段」的位置检查是否已经用尽，因此单次匹配不可中断，最坏超出一个字段的
//     求值时间（traffic-filter.md §4）。
//   - 不是并发安全的。一次 search 扫描只有一个回调 goroutine 在求值，所以本类型不做加锁；同一份
//     预算不要交给多个 goroutine 同时使用。
//
// 为什么用计量器而不是「每条记录用剩余预算建一个短 context」：`context.WithTimeout` 每条记录都要
// 分配一个 timer 并注册到父 context，扫描量级（缓存全量，可能上万条）下这些 timer 既是额外分配，
// 也要逐个 cancel 才不泄漏；而且剩余预算仍然要由调用方按求值耗时扣减，计量器是同一套逻辑的更小
// 实现（一条记录之外只多一个结构体，字段求值只多两次时钟读数）。
type EvaluationBudget struct {
	// limit 是本次调用允许的累计求值时间。
	limit time.Duration
	// spent 是已累计的求值时间。
	spent time.Duration
	// now 是时钟读数来源：生产用 time.Now，单测注入可控时钟来精确断言累计语义。
	now func() time.Time
}

// NewEvaluationBudget 用系统单调时钟构造预算。
//
// limit 必须来自调用方的显式设置（search 为 SearchFilterBudget）。非正值表示「立即用尽」，
// 不会被解释成「无限制」：把缺少预算静默当成不限时会让这个安全边界凭空消失。
func NewEvaluationBudget(limit time.Duration) *EvaluationBudget {
	return &EvaluationBudget{limit: limit, now: time.Now}
}

// Spent 返回已累计的求值时间（只用于诊断与测试）。
func (b *EvaluationBudget) Spent() time.Duration {
	if b == nil {
		return 0
	}
	return b.spent
}

// exhausted 报告累计求值时间是否已经用尽预算。
//
// nil 预算表示调用方没有限制（`Evaluate` 的语义），不是「已用尽」。
func (b *EvaluationBudget) exhausted() bool {
	if b == nil {
		return false
	}
	return b.spent >= b.limit
}

// start 标记一次谓词求值的开始时刻；nil 预算返回零值时间。
func (b *EvaluationBudget) start() time.Time {
	if b == nil {
		return time.Time{}
	}
	return b.now()
}

// charge 把一次谓词求值的耗时计入累计量。
//
// started 为 nil 预算的零值时间时直接返回：`time.Time{}` 不是合法读数，拿它算 `Sub` 会得到
// 巨大正数，把预算瞬间耗尽。
func (b *EvaluationBudget) charge(started time.Time) {
	if b == nil || started.IsZero() || b.now == nil {
		return
	}
	b.spent += b.now().Sub(started)
}
