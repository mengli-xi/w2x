// Package filter 实现 traffic 过滤表达式：DSL 解析、三值（Kleene）求值、Go 正则编译与预算，
// 以及可以下推给 Whistle 的 URL 必要条件提取。
//
// 边界：
//   - 纯计算。不读取 Whistle、不访问文件系统、不做 capture 规范化与投影。
//   - 字段取值由调用方通过 Fields 提供。status 的十进制字符串、header 的
//     "name: value" 行拼接、body 的 UTF-8 replacement 解码都属于规范化层，不在本包。
//   - 正则只在本进程内按 Go 原生语法执行；每个谓词编译一次，跨 capture 复用。
//
// 求值不启动 goroutine：取消由调用方 context 给出、求值总预算由调用方的 EvaluationBudget 给出，
// 两者都只在「读取下一个字段之前」检查，因此超时或取消后不会留下仍在跑的匹配工作（ADR 0018 R26）。
package filter

import "context"

// Field 是过滤字段的身份。wait 的 summary 直接把字段名当 JSON 键输出，改名等于改公共输出。
type Field string

// 固定的过滤字段集合。集合是闭合的：调用方不能扩展，也不能为未知字段伪造取值。
const (
	FieldURL        Field = "url"
	FieldDomain     Field = "domain"
	FieldMethod     Field = "method"
	FieldStatus     Field = "status"
	FieldReqHeaders Field = "req.headers"
	FieldResHeaders Field = "res.headers"
	FieldReqBody    Field = "req.body"
	FieldResBody    Field = "res.body"
)

// AllFields 是字段集合的固定顺序。
// 诊断输出按这个顺序遍历，避免 Go map 迭代顺序影响对比和日志。
var AllFields = []Field{
	FieldURL,
	FieldDomain,
	FieldMethod,
	FieldStatus,
	FieldReqHeaders,
	FieldResHeaders,
	FieldReqBody,
	FieldResBody,
}

// FieldState 表示一个字段取值的可信程度。
//
// 子串/正则在前缀命中可证明 true；完全相等必须有完整字段。不可用的字段一律 unknown。
type FieldState uint8

const (
	// FieldUnavailable 表示没有可读内容（正文缺失、请求未结束、响应不存在等）：
	// 任何谓词都只能得 unknown，不能被当成「已完整检查为空」。
	//
	// 它是零值：Fields 实现漏填字段时落到「不可用」而不是「可用但为空」，
	// 否则过滤会静默把缺失当成查过且不命中。
	FieldUnavailable FieldState = iota
	// FieldAvailable 表示 Text 是该字段的完整内容。
	FieldAvailable
	// FieldTruncated 表示 Text 只是前缀：子串/正则命中可证明 true，未命中只能得 unknown；
	// 完全相等不能用前缀证明，始终是 unknown。
	FieldTruncated
)

// FieldValue 是一个过滤字段的取值。
type FieldValue struct {
	// State 是取值的可信程度；FieldUnavailable 时 Text 被忽略。
	State FieldState
	// Text 是候选文本。取值形状由 Fields 的实现负责（status 用十进制字符串，header 按观察
	// 顺序拼成 "name: value" 行并以 LF 连接）。
	Text string
}

// AvailableField 构造完整可用的字段取值。
func AvailableField(text string) FieldValue { return FieldValue{State: FieldAvailable, Text: text} }

// TruncatedField 构造只有前缀的字段取值。
func TruncatedField(text string) FieldValue { return FieldValue{State: FieldTruncated, Text: text} }

// UnavailableField 构造不可用的字段取值。
func UnavailableField() FieldValue { return FieldValue{State: FieldUnavailable} }

// Fields 按过滤字段取值。测试与命令层都通过这个窄接口接入，避免 filter 依赖 capture 结构。
type Fields interface {
	// FieldValue 返回字段 f 的取值。实现必须对每个固定字段都返回确定状态；
	// 不知道就是 FieldUnavailable，不能返回空字符串冒充「查过且为空」。
	FieldValue(f Field) FieldValue
}

// Truth 是三值逻辑的取值。字符串形式直接进入 wait 的 finalFilterResult 输出。
type Truth string

const (
	TruthTrue    Truth = "true"
	TruthFalse   Truth = "false"
	TruthUnknown Truth = "unknown"
)

// Evaluation 是单条 capture 的求值结果。
//
// UnknownFields 只在 Value 为 unknown 时非空，按 AllFields 顺序去重。
// 被短路分支里的缺失字段不会出现在结果里：true/false 是确定的 closed result。
type Evaluation struct {
	Value         Truth   `json:"value"`
	UnknownFields []Field `json:"unknownFields"`
}

// DiagnosticInput 是一条 capture 的求值事实，用于聚合 unknown 诊断。
type DiagnosticInput struct {
	// TrafficID 用于按请求去重：同一请求的多轮求值只算一个 unknown。
	TrafficID string
	// Evaluation 是该请求的求值结果。
	Evaluation Evaluation
}

// Diagnostics 是 wait/search summary 需要的 unknown 聚合。
type Diagnostics struct {
	// UnknownCount 是最终结果为 unknown 的 distinct trafficId 数量。
	UnknownCount int `json:"unknownCount"`
	// UnknownByField 是「哪些字段让结果无法确定」的 distinct trafficId 计数。
	// 永远非 nil，保证 JSON 输出是 {} 而不是 null。
	UnknownByField map[Field]int `json:"unknownByField"`
}

// AggregateDiagnostics 按 distinct trafficId 聚合 unknown 诊断。
//
// 只有最终结果为 unknown 的条目参与聚合：true/false 即使计算途中遇到过 unknown 也不计入，
// 否则会把「已经能证明命中」的请求误报成诊断噪声。
func AggregateDiagnostics(inputs []DiagnosticInput) Diagnostics {
	unknownByTrafficID := make(map[string]map[Field]struct{})
	for _, input := range inputs {
		if input.Evaluation.Value != TruthUnknown {
			continue
		}
		fields, ok := unknownByTrafficID[input.TrafficID]
		if !ok {
			fields = make(map[Field]struct{}, len(input.Evaluation.UnknownFields))
			unknownByTrafficID[input.TrafficID] = fields
		}
		for _, field := range input.Evaluation.UnknownFields {
			fields[field] = struct{}{}
		}
	}
	unknownByField := make(map[Field]int, len(AllFields))
	for _, field := range AllFields {
		count := 0
		for _, fields := range unknownByTrafficID {
			if _, ok := fields[field]; ok {
				count++
			}
		}
		if count > 0 {
			unknownByField[field] = count
		}
	}
	return Diagnostics{UnknownCount: len(unknownByTrafficID), UnknownByField: unknownByField}
}

// NodeKind 是一棵过滤 AST 节点的种类。
type NodeKind uint8

const (
	// NodePredicate 是叶子谓词。
	NodePredicate NodeKind = iota + 1
	// NodeAnd 是合取；左右都必须成立。
	NodeAnd
	// NodeOr 是析取；任一成立即可。DSL 没有取反，所以没有 Not。
	NodeOr
)

// PatternKind 是谓词的匹配方式。
type PatternKind uint8

const (
	// PatternSubstring 是大小写折叠后的子串匹配。
	PatternSubstring PatternKind = iota + 1
	// PatternRegex 是 Go 原生正则匹配。
	PatternRegex
	// PatternExact 是 method/status 的列表完全相等匹配（status 支持 Nxx）。
	PatternExact
)

// Pattern 是一个谓词的匹配式。
type Pattern struct {
	Kind PatternKind
	// Substring 是非正则 pattern 的原文；子串的大小写折叠在编译期完成。
	Substring string
	// Values 是 PatternExact 已校验、小写折叠后的列表项。
	Values []string
	// Source 是 PatternRegex 的源码（不含两侧斜杠）。
	Source string
	// Flags 是 PatternRegex 的原始 flags，只含 i/m/s/u 且不重复。
	Flags string
}

// Predicate 是叶子谓词：字段 + 匹配式。
type Predicate struct {
	Field   Field
	Pattern Pattern
}

// Node 是一棵过滤 AST。
//
// 它只描述结构，不含任何取值或匹配状态。平衡构造（而不是左深链）保证 32 条平铺谓词
// 不会因为解析器实现细节被判超深。
type Node struct {
	Kind      NodeKind
	Predicate *Predicate
	Left      *Node
	Right     *Node
	// index 是谓词在 Filter.matchers 中的下标，只由 Compile 填充。
	index int
}

// Filter 是编译完成的过滤表达式：AST + 可复用的匹配器 + 已提取的下推条件。
//
// 编译后不可变，多个 goroutine 可以并发求值（每次求值有自己的字段缓存）。
// 不含原始表达式文本，避免把可能含敏感字面量的输入留在对象里被顺手写进日志。
type Filter struct {
	root     *Node
	matchers []compiledPattern
	hasRegex bool
	pushdown Pushdown
}

// Root 返回 AST（只读用途，例如命令层自定义诊断）。调用方不得修改返回的树。
func (f *Filter) Root() *Node { return f.root }

// ContainsRegex 报告 AST 是否含正则谓词。
//
// 本包所有谓词都在进程内执行，这个信息只用于诊断和 summary，不代表需要切换执行路径。
func (f *Filter) ContainsRegex() bool { return f.hasRegex }

// Pushdown 返回编译期算好的 URL 下推提取结果。
func (f *Filter) Pushdown() Pushdown { return f.pushdown }

// Evaluate 对单条 capture 做三值求值，不设累计求值预算。
//
// 每次读取字段之前检查 context 截止：超时返回 FILTER_EVALUATION_TIMEOUT，取消返回
// CLI_COMMAND_CANCELLED。求值不启动 goroutine，因此返回后不会留下仍在消耗 CPU 的匹配。
// 需要「只计求值时间的总预算」（search 的 5s，R26）时用 EvaluateWithBudget。
func (f *Filter) Evaluate(ctx context.Context, fields Fields) (Evaluation, error) {
	return evaluate(ctx, f, fields, nil)
}

// EvaluateWithBudget 与 Evaluate 相同，但把真正的求值耗时计入 budget。
//
// budget 为 nil 等价于 Evaluate；预算用尽时在下一个谓词开始匹配之前返回
// FILTER_EVALUATION_TIMEOUT。预算跨多次调用累计，因此调用方为「一次命令调用」只建一个预算，
// 不要在每条记录前重建：那样只会得到单条记录的预算，而不是整次扫描的预算。
func (f *Filter) EvaluateWithBudget(
	ctx context.Context,
	fields Fields,
	budget *EvaluationBudget,
) (Evaluation, error) {
	return evaluate(ctx, f, fields, budget)
}
