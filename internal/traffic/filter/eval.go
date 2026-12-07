package filter

import (
	"context"
	"errors"
	"strings"

	"w2x/internal/protocol"
)

// evaluator 持有单次求值的上下文、字段缓存与匹配器引用。
//
// 生命周期与一次 Evaluate 完全相同：不需要锁，也不会把大字段文本跨 capture 泄漏。
type evaluator struct {
	ctx    context.Context
	filter *Filter
	fields Fields
	// budget 是调用方给出的累计求值预算；nil 表示只看 ctx（wait 与单测的用法）。
	budget     *EvaluationBudget
	candidates map[Field]candidate
	lowered    map[Field]string
}

// candidate 是套用单字段预算之后的取值。
type candidate struct {
	text      string
	truncated bool
	available bool
}

// evaluate 是一次求值的入口。
//
// budget 为 nil 时预算完全由 ctx 决定；非 nil 时按谓词累计求值耗时，用尽即报
// FILTER_EVALUATION_TIMEOUT。两条路径都不启动 goroutine。
func evaluate(ctx context.Context, f *Filter, fields Fields, budget *EvaluationBudget) (Evaluation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if fields == nil {
		// 装配漏接线时给稳定 internal 错误，而不是让整个命令 panic 掉。
		return Evaluation{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Filter fields are unavailable", nil)
	}
	e := &evaluator{
		ctx:        ctx,
		filter:     f,
		fields:     fields,
		budget:     budget,
		candidates: make(map[Field]candidate, len(AllFields)),
		lowered:    make(map[Field]string, len(AllFields)),
	}
	return e.node(f.root)
}

// node 按 Kleene 真值表求值，并按左侧结果短路。
//
// 短路不只是优化：`m:get && resB:...` 在 method 已经证伪后不应该再去读 3 MiB 响应体，
// 也不应该把没求值的字段记进 unknown 诊断。
func (e *evaluator) node(n *Node) (Evaluation, error) {
	if n.Kind == NodePredicate {
		return e.predicate(n)
	}
	left, err := e.node(n.Left)
	if err != nil {
		return Evaluation{}, err
	}
	if n.Kind == NodeAnd && left.Value == TruthFalse {
		return determined(TruthFalse), nil
	}
	if n.Kind == NodeOr && left.Value == TruthTrue {
		return determined(TruthTrue), nil
	}
	right, err := e.node(n.Right)
	if err != nil {
		return Evaluation{}, err
	}
	if n.Kind == NodeAnd {
		return kleeneAnd(left, right), nil
	}
	return kleeneOr(left, right), nil
}

// predicate 求值一个叶子谓词。
func (e *evaluator) predicate(n *Node) (Evaluation, error) {
	// 截止检查放在字段之间：这是「即将开始一次可能很贵的匹配」的位置。单次匹配本身
	// 不可中断（Go regexp 没有 context 接口），因此最坏超出预算是单个字段的求值时间。
	if err := e.ctx.Err(); err != nil {
		return Evaluation{}, contextFailure(err)
	}
	// 累计求值预算同样只在这里检查：调用方在记录之间做的读取/解码/规范化/投影不进入计量，
	// 所以慢 I/O 不会把合法查询变成超时。
	if e.budget.exhausted() {
		return Evaluation{}, evaluationTimeoutError(nil)
	}
	started := e.budget.start()
	// 计时只覆盖这次谓词的求值（读字段、折叠大小写、匹配），不含记录之间的任何工作。
	defer func() { e.budget.charge(started) }()
	field := n.Predicate.Field
	value := e.candidate(field)
	if !value.available {
		return unknown(field), nil
	}
	pattern := e.filter.matchers[n.index]
	var matched bool
	switch pattern.kind {
	case PatternExact:
		// 完全相等必须有完整字段；前缀恰好等于 token 也不能证明最终值相等。
		if value.truncated {
			return unknown(field), nil
		}
		matched = matchExact(field, pattern.values, value.text)
	case PatternRegex:
		// 正则按原样匹配：显式 i flag 才是大小写不敏感，不受子串折叠影响。
		matched = pattern.re.MatchString(value.text)
	default:
		// 子串谓词：两侧都折叠。针在编译期已折叠，这里只折叠候选。
		matched = strings.Contains(e.loweredText(field, value.text), pattern.needle)
	}
	if matched {
		return determined(TruthTrue), nil
	}
	if value.truncated {
		// 只有前缀且没命中：可能是被截断的部分才命中，不能证明 false。
		return unknown(field), nil
	}
	return determined(TruthFalse), nil
}

// loweredText 惰性把候选文本折叠成小写并缓存。
//
// 同一字段可能被多个谓词读取，3 MiB 正文的小写化不该重复付出；正则谓词不需要折叠，
// 因此折叠是惰性的而不是每个字段都做。折叠用 Go strings.ToLower（逐码点简单映射），
// 与 JS toLowerCase 的差异见 docs/traffic-filter.md。
func (e *evaluator) loweredText(field Field, text string) string {
	if cached, ok := e.lowered[field]; ok {
		return cached
	}
	lowered := strings.ToLower(text)
	e.lowered[field] = lowered
	return lowered
}

// candidate 读取字段并套用单字段预算。
//
// 超出 FieldMatchLimitBytes 的部分按「只有前缀」处理：子串/正则命中仍是 true，未命中只能是 unknown；
// 完全相等的谓词必须等待完整字段，不能用前缀证明 true。
// 截断按字节进行，可能切开多字节字符：
// 子串匹配是字节比较，正则会把这些字节当作 U+FFFD，两者都只会让结果偏保守。
func (e *evaluator) candidate(field Field) candidate {
	if cached, ok := e.candidates[field]; ok {
		return cached
	}
	value := e.fields.FieldValue(field)
	result := candidate{}
	switch value.State {
	case FieldAvailable:
		result.available = true
		result.text = value.Text
	case FieldTruncated:
		result.available = true
		result.truncated = true
		result.text = value.Text
	default:
		result.available = false
	}
	if result.available && len(result.text) > FieldMatchLimitBytes {
		result.text = result.text[:FieldMatchLimitBytes]
		result.truncated = true
	}
	e.candidates[field] = result
	return result
}

// isDeadline 判断 context 结束原因是否为超时。
func isDeadline(err error) bool { return errors.Is(err, context.DeadlineExceeded) }

// kleeneAnd 实现合取的 Kleene 真值表：一假即假，全真才真，其余 unknown。
func kleeneAnd(left, right Evaluation) Evaluation {
	if left.Value == TruthFalse || right.Value == TruthFalse {
		return determined(TruthFalse)
	}
	if left.Value == TruthTrue && right.Value == TruthTrue {
		return determined(TruthTrue)
	}
	return unknownFrom(left, right)
}

// kleeneOr 实现析取的 Kleene 真值表：一真即真，全假才假，其余 unknown。
func kleeneOr(left, right Evaluation) Evaluation {
	if left.Value == TruthTrue || right.Value == TruthTrue {
		return determined(TruthTrue)
	}
	if left.Value == TruthFalse && right.Value == TruthFalse {
		return determined(TruthFalse)
	}
	return unknownFrom(left, right)
}

// determined 构造确定结果：确定结果不带 unknown 字段，即使短路前见过缺失字段。
func determined(value Truth) Evaluation {
	return Evaluation{Value: value, UnknownFields: []Field{}}
}

// unknown 构造单字段 unknown 结果。
func unknown(field Field) Evaluation {
	return Evaluation{Value: TruthUnknown, UnknownFields: []Field{field}}
}

// unknownFrom 合并两侧的 unknown 字段并按 AllFields 顺序去重。
func unknownFrom(left, right Evaluation) Evaluation {
	seen := make(map[Field]struct{}, len(left.UnknownFields)+len(right.UnknownFields))
	for _, field := range left.UnknownFields {
		seen[field] = struct{}{}
	}
	for _, field := range right.UnknownFields {
		seen[field] = struct{}{}
	}
	fields := make([]Field, 0, len(seen))
	for _, field := range AllFields {
		if _, ok := seen[field]; ok {
			fields = append(fields, field)
		}
	}
	return Evaluation{Value: TruthUnknown, UnknownFields: fields}
}

// contextFailure 把 context 结束原因映射成稳定错误。
//
// 截止用 FILTER_EVALUATION_TIMEOUT，取消用 CLI_COMMAND_CANCELLED：
// 两者都是 operational，但 Agent 的恢复动作不同，不能混成一个码。
func contextFailure(err error) error {
	if isDeadline(err) {
		return evaluationTimeoutError(err)
	}
	return protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeCancelled,
		"Command was cancelled", nil)
}
