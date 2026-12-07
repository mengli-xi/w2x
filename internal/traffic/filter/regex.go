package filter

import (
	"regexp"
	"regexp/syntax"
	"strings"
)

// RegexOutcome 是一次正则编译尝试的结果类别。
//
// ADR 0014 要求统计同时保留成功分母，不能只收失败样本，所以成功也是独立的 outcome。
type RegexOutcome string

const (
	// RegexOutcomeCompiled 表示编译成功，会真正参与匹配。
	RegexOutcomeCompiled RegexOutcome = "compiled"
	// RegexOutcomeUnsupported 表示命中预扫的「Go 不支持」构造。
	RegexOutcomeUnsupported RegexOutcome = "unsupported"
	// RegexOutcomeSyntaxInvalid 表示 Go 语法解析或编译失败。
	RegexOutcomeSyntaxInvalid RegexOutcome = "syntax-invalid"
	// RegexOutcomeLimitExceeded 表示编译后的指令数超过上限。
	RegexOutcomeLimitExceeded RegexOutcome = "limit-exceeded"
)

// RegexCompileEvent 是一次正则编译尝试的可观测事实。
//
// 只含稳定分类和 flags：正则源码可能含 Token、Cookie 或业务字面量，不能进入日志（ADR 0014）。
type RegexCompileEvent struct {
	// Field 是该谓词匹配的字段。
	Field Field
	// Flags 是表达式里写的 flags，只可能包含 i/m/s/u。
	Flags string
	// Outcome 是本次编译的结果类别。
	Outcome RegexOutcome
	// Construct 是 Outcome 为 unsupported 时的固定构造类别，其他情况为空。
	Construct string
}

// RegexObserver 是正则编译观察点。
//
// 检查点 5 的 personal 正则专项统计通过它接入；本包只提供注入点，默认（nil）不记录任何东西，
// distribution 也不打包 sink。实现必须自己保证并发安全与落盘失败不影响过滤结果。
type RegexObserver interface {
	ObserveRegexCompile(event RegexCompileEvent)
}

// compiledPattern 是一个谓词编译后的匹配器：子串谓词只需要折叠好的针，
// 完全相等谓词保留已解析的列表，正则谓词只需要编译一次的程序。它只在编译期产生，求值时只读。
type compiledPattern struct {
	kind   PatternKind
	needle string
	values []string
	re     *regexp.Regexp
}

// Options 是编译选项。零值即生产默认：不观察、使用 MaxRegexInstructions。
type Options struct {
	// Observer 是可选的正则编译观察点。
	Observer RegexObserver
	// MaxInstructions 覆盖正则指令数上限；0 表示用 MaxRegexInstructions。测试用它验证边界。
	MaxInstructions int
}

// Compile 解析表达式并编译其中的正则，产出一个可以跨 capture 复用的 Filter。
//
// 顺序保证「读源之前校验」：字节上限、词法、语法、谓词/正则配额、flags、正则源码长度都在
// Parse 里完成，正则预扫与 Go 编译紧随其后，之后才可能开始读取流量。
func Compile(source string, options Options) (*Filter, error) {
	root, err := Parse(source)
	if err != nil {
		return nil, err
	}
	matchers := make([]compiledPattern, 0, 8)
	hasRegex := false
	if err := walkPredicates(root, func(n *Node) error {
		pattern := n.Predicate.Pattern
		n.index = len(matchers)
		if pattern.Kind == PatternExact {
			matchers = append(matchers, compiledPattern{kind: PatternExact, values: pattern.Values})
			return nil
		}
		if pattern.Kind == PatternSubstring {
			// 子串匹配在编译期折叠大小写：一次编译、多次求值，不必每条 capture 折叠针。
			matchers = append(matchers, compiledPattern{kind: PatternSubstring, needle: strings.ToLower(pattern.Substring)})
			return nil
		}
		hasRegex = true
		compiled, err := compileRegex(n.Predicate.Field, pattern, options)
		if err != nil {
			return err
		}
		matchers = append(matchers, compiledPattern{kind: PatternRegex, re: compiled})
		return nil
	}); err != nil {
		return nil, err
	}
	return &Filter{
		root:     root,
		matchers: matchers,
		hasRegex: hasRegex,
		pushdown: extractPushdown(root),
	}, nil
}

// walkPredicates 按 AST 顺序访问所有谓词节点。
func walkPredicates(n *Node, visit func(*Node) error) error {
	if n == nil {
		return nil
	}
	if n.Kind == NodePredicate {
		return visit(n)
	}
	if err := walkPredicates(n.Left, visit); err != nil {
		return err
	}
	return walkPredicates(n.Right, visit)
}

// compileRegex 把一个正则谓词编译成可复用的匹配器。
//
// 判定顺序是固定的：
//  1. 预扫源码，命中「JS 合法而 Go 不支持」的构造就报 FILTER_REGEX_UNSUPPORTED；
//  2. 交给 Go 原生语法解析与编译，失败即 FILTER_SYNTAX_INVALID；
//  3. 数编译后的指令数，超过上限报 FILTER_LIMIT_EXCEEDED。
//
// 第 1 步必须自己预扫：Go 把 `(?<=a)b` 报成 invalid named capture，靠 Go 的报错文字无法
// 区分「Go 不支持」和「写错了」（ADR 0018）。
func compileRegex(field Field, pattern Pattern, options Options) (*regexp.Regexp, error) {
	observe := func(event RegexCompileEvent) {
		if options.Observer != nil {
			options.Observer.ObserveRegexCompile(event)
		}
	}
	if construct, ok := scanUnsupportedRegex(pattern.Source); ok {
		observe(RegexCompileEvent{Field: field, Flags: pattern.Flags, Outcome: RegexOutcomeUnsupported, Construct: construct})
		return nil, regexUnsupportedError(construct)
	}

	source := goRegexSource(pattern.Source, pattern.Flags)
	tree, err := syntax.Parse(source, syntax.Perl)
	if err != nil {
		observe(RegexCompileEvent{Field: field, Flags: pattern.Flags, Outcome: RegexOutcomeSyntaxInvalid})
		return nil, syntaxInvalidError()
	}
	limit := MaxRegexInstructions
	if options.MaxInstructions > 0 {
		limit = options.MaxInstructions
	}
	// 先看展开后的指令数再决定是否真的构建 regexp：重复展开是唯一会放大程序规模的地方，
	// 超限的表达式在这里停住，不再让 regexp 包重复展开一遍。
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil {
		observe(RegexCompileEvent{Field: field, Flags: pattern.Flags, Outcome: RegexOutcomeSyntaxInvalid})
		return nil, syntaxInvalidError()
	}
	if len(prog.Inst) > limit {
		observe(RegexCompileEvent{Field: field, Flags: pattern.Flags, Outcome: RegexOutcomeLimitExceeded})
		return nil, limitError(LimitRegexInst, limit)
	}
	compiled, err := regexp.Compile(source)
	if err != nil {
		observe(RegexCompileEvent{Field: field, Flags: pattern.Flags, Outcome: RegexOutcomeSyntaxInvalid})
		return nil, syntaxInvalidError()
	}
	observe(RegexCompileEvent{Field: field, Flags: pattern.Flags, Outcome: RegexOutcomeCompiled})
	return compiled, nil
}

// goRegexSource 把 JS flags 映射成 Go 的内联 flags。
//
// i/m/s 分别对应 (?i)/(?m)/(?s)；u 只接受、不改变行为——Go 始终按 UTF-8/Unicode 语义匹配，
// 无法也不声称恢复 JS 的 u/non-u 两套行为（ADR 0018）。
func goRegexSource(source, flags string) string {
	prefix := make([]byte, 0, 5)
	for _, flag := range []byte{'i', 'm', 's'} {
		if strings.IndexByte(flags, flag) >= 0 {
			prefix = append(prefix, flag)
		}
	}
	if len(prefix) == 0 {
		return source
	}
	return "(?" + string(prefix) + ")" + source
}

// scanUnsupportedRegex 预扫正则源码，返回第一个「JS 合法而 Go 不支持」的确定构造。
//
// 只做词法级判断（转义、字符类、分组前缀、重复次数），不试图当解析器：
// 它只需保证两类结论可靠——命中即真的不支持；没命中就交给 Go 判定。
// 因此遇到任何拿不准的写法都选择「不命中」，让 Go 的语法错误去报 SYNTAX_INVALID。
func scanUnsupportedRegex(source string) (string, bool) {
	// frames 记录每个分组的最大展开倍数；frames[0] 是顶层。元素语义是「该分组内已见到的
	// 最大重复倍数」，分组关闭时再乘上分组自身的量词，用来模拟 Go 的嵌套重复乘积上限。
	frames := []int64{1}
	// lastAtom 表示上一个元素能否直接接量词。`(`、`|` 之后不能，因此紧跟的 `{...}`
	// 在 JS 里是字面量、在 Go 里是「缺少重复参数」的语法错误，两边都不该判成 unsupported。
	lastAtom := false
	index := 0
	for index < len(source) {
		switch c := source[index]; {
		case c == '\\':
			if construct, ok := escapeConstruct(source, index); ok {
				return construct, true
			}
			index = skipEscape(source, index)
			lastAtom = true
		case c == '[':
			construct, found, next := scanCharacterClass(source, index)
			if found {
				return construct, true
			}
			index = next
			lastAtom = true
		case c == '(':
			if construct, ok := groupConstruct(source, index); ok {
				return construct, true
			}
			frames = append(frames, 1)
			index++
			lastAtom = false
		case c == ')':
			if len(frames) == 1 {
				// 多余的右括号：Go 会报语法错误，这里不参与展开倍数计算，
				// 也不能回退到空栈（否则下面的父帧访问会越界）。
				index++
				lastAtom = true
				break
			}
			inner := frames[len(frames)-1]
			frames = frames[:len(frames)-1]
			index++
			if quantifier, ok := readQuantifier(source, index); ok {
				index = quantifier.end
				if quantifier.count() > MaxRepeatCount {
					return ConstructRepeatLimit, true
				}
				// 分组自身的量词会把组内展开倍数放大。
				inner *= quantifier.count()
				if inner > MaxRepeatCount {
					return ConstructRepeatLimit, true
				}
			}
			if inner > frames[len(frames)-1] {
				frames[len(frames)-1] = inner
			}
			lastAtom = true
		case c == '|':
			index++
			lastAtom = false
		case c == '*', c == '+', c == '?':
			// `*`/`+`/`?` 不参与 Go 的重复乘积上限（它们不展开成固定次数），但仍要吃掉
			// 可能跟随的懒惰标记，避免把 `?` 误当成量词。
			index++
			if index < len(source) && source[index] == '?' {
				index++
			}
			lastAtom = true
		case c == '{':
			quantifier, ok := readQuantifier(source, index)
			if !ok || !lastAtom {
				// 不构成量词：Go 与 JS 都会把它当前面的字面量字符。
				index++
				lastAtom = true
				continue
			}
			index = quantifier.end
			lastAtom = true
			if quantifier.maximum < quantifier.minimum && quantifier.maximum >= 0 {
				// {5,2} 在 JS 里也是语法错误，交给 Go 报 SYNTAX_INVALID。
				continue
			}
			if quantifier.count() > MaxRepeatCount {
				return ConstructRepeatLimit, true
			}
			current := &frames[len(frames)-1]
			if quantifier.count() > *current {
				*current = quantifier.count()
			}
			if *current > MaxRepeatCount {
				return ConstructRepeatLimit, true
			}
		default:
			// 普通字符、`.`、`^`、`$` 都按一个原子处理；UTF-8 多字节字符逐字节前进也不会
			// 撞上结构字符（结构字符都是 ASCII）。
			index++
			lastAtom = true
		}
	}
	return "", false
}

// quantifier 是一个 `{m}` / `{m,}` / `{m,n}` 形式的重复次数。
type quantifier struct {
	minimum int64
	// maximum 为 -1 表示 `{m,}`（无上界）。
	maximum int64
	// end 是量词结束后的下标。
	end int
}

// count 返回用于上限判定的重复次数。
//
// `{m,}` 没有上界，按 m 计：Go 的 repeatIsValid 在 Max 为 -1 时同样用 Min，
// 这样两边的「嵌套重复乘积」判定一致。
func (q quantifier) count() int64 {
	if q.maximum < 0 {
		return q.minimum
	}
	return q.maximum
}

// readQuantifier 在 index 处读取 `{m}` / `{m,}` / `{m,n}`，不匹配任何形式时返回 false。
//
// 只认纯数字形式：`{a}`、`{1 }` 之类的写法在 JS 与 Go 里都是字面量。
func readQuantifier(source string, index int) (quantifier, bool) {
	if index >= len(source) || source[index] != '{' {
		return quantifier{}, false
	}
	cursor := index + 1
	minimum, ok := readDecimal(source, &cursor)
	if !ok {
		return quantifier{}, false
	}
	if cursor < len(source) && source[cursor] == '}' {
		return quantifier{minimum: minimum, maximum: minimum, end: cursor + 1}, true
	}
	if cursor >= len(source) || source[cursor] != ',' {
		return quantifier{}, false
	}
	cursor++
	if cursor < len(source) && source[cursor] == '}' {
		return quantifier{minimum: minimum, maximum: -1, end: cursor + 1}, true
	}
	maximum, ok := readDecimal(source, &cursor)
	if !ok || cursor >= len(source) || source[cursor] != '}' {
		return quantifier{}, false
	}
	return quantifier{minimum: minimum, maximum: maximum, end: cursor + 1}, true
}

// readDecimal 读取一段连续十进制数字。数字上限按 MaxRepeatCount 饱和，避免溢出。
func readDecimal(source string, cursor *int) (int64, bool) {
	start := *cursor
	var value int64
	for *cursor < len(source) && isASCIIDigit(source[*cursor]) {
		if value <= MaxRepeatCount {
			value = value*10 + int64(source[*cursor]-'0')
		}
		(*cursor)++
	}
	if *cursor == start {
		return 0, false
	}
	return value, true
}

// groupConstruct 识别 Go 不支持的分组前缀。
func groupConstruct(source string, index int) (string, bool) {
	rest := source[index:]
	switch {
	case strings.HasPrefix(rest, "(?="), strings.HasPrefix(rest, "(?!"):
		return ConstructLookahead, true
	case strings.HasPrefix(rest, "(?<="), strings.HasPrefix(rest, "(?<!"):
		return ConstructLookbehind, true
	case strings.HasPrefix(rest, "(?>"):
		return ConstructAtomicGroup, true
	}
	return "", false
}

// escapeConstruct 识别 Go 不支持的转义写法。
//
// 字符类内部同样适用：`[\1]`、`[\u0041]` 在 JS 里是合法的八进制/Unicode 转义，Go 一律拒绝。
func escapeConstruct(source string, index int) (string, bool) {
	if index+1 >= len(source) {
		// 结尾孤立反斜杠：Go 会报语法错误，不在这里判定。
		return "", false
	}
	next := source[index+1]
	switch {
	case next >= '1' && next <= '9':
		// JS Annex B 把 `\8`、`\9` 当 identity escape（字面量 8/9），Go 一律拒绝；后面是否
		// 还跟数字都不改变这一点（`\80` 也不是八进制）。
		if next == '8' || next == '9' {
			return ConstructIdentityEscape, true
		}
		// `\12`、`\123` 这类两位以上八进制 Go 接受，不报错；两边含义差异见
		// docs/traffic-filter.md 的差异清单。
		if index+2 < len(source) && isOctalDigit(source[index+2]) {
			return "", false
		}
		return ConstructBackreference, true
	case next == 'k':
		if index+2 < len(source) && source[index+2] == '<' {
			return ConstructBackreference, true
		}
		// `\k` 后面不是 `<`：JS Annex B 当字面量 k，Go 拒绝。
		return ConstructIdentityEscape, true
	case next == 'p' || next == 'P':
		// ES 的 u 模式允许 `\p{Script=Greek}` 这类「属性=值」写法；Go 只认不带 `=` 的属性名
		// （`\p{Greek}`、`\p{L}`）。这里只按 `=` 判定，不校验属性名：属性名错误应由 Go 报
		// SYNTAX_INVALID，而不是被误判成「Go 不支持」。
		if name, ok := unicodePropertyName(source, index); ok && strings.ContainsRune(name, '=') {
			return ConstructUnicodeProperty, true
		}
	case next == 'u':
		return ConstructUnicodeEscape, true
	case next == 'c':
		return ConstructControlEscape, true
	case next == 'Z':
		return ConstructEndTextEscape, true
	case next == 'e':
		return ConstructEscapeE, true
	}
	return "", false
}

// unicodePropertyName 返回 `\p{...}` / `\P{...}` 里的属性名。
//
// 只接受完整的 `{...}`：未闭合的写法交给 Go 报语法错误，预扫不猜测。
func unicodePropertyName(source string, index int) (string, bool) {
	if index+2 >= len(source) || source[index+2] != '{' {
		return "", false
	}
	end := strings.IndexByte(source[index+3:], '}')
	if end < 0 {
		return "", false
	}
	return source[index+3 : index+3+end], true
}

// skipEscape 跳过一段转义。`\Q...\E`、`\x{...}`、`\p{...}` 要整体跳过，
// 否则后面的花括号会被误认成重复次数。
func skipEscape(source string, index int) int {
	if index+1 >= len(source) {
		return len(source)
	}
	next := source[index+1]
	if next == 'Q' {
		if end := strings.Index(source[index+2:], `\E`); end >= 0 {
			return index + 2 + end + 2
		}
		return len(source)
	}
	if (next == 'x' || next == 'p' || next == 'P') && index+2 < len(source) && source[index+2] == '{' {
		if end := strings.IndexByte(source[index+3:], '}'); end >= 0 {
			return index + 3 + end + 1
		}
		return len(source)
	}
	return index + 2
}

// scanCharacterClass 跳过一段字符类，同时识别 `[^]`。
//
// 闭合规则按 JS 走（`]` 紧跟 `[` 或 `[^` 时立即闭合）：`[]a]` 在 JS 里是「空类 + 字面量 a]」，
// 在 Go 里却是「包含 ] 和 a 的类」，我们要按用户实际写的那一层语义判断。
func scanCharacterClass(source string, start int) (construct string, found bool, next int) {
	index := start + 1
	negated := false
	if index < len(source) && source[index] == '^' {
		negated = true
		index++
	}
	if index < len(source) && source[index] == ']' {
		if negated && !classClosesLater(source, index+1) {
			// JS 的 `[^]` 是「任意字符」，而 Go 把紧跟 `[^` 的 `]` 当成类内字面量，
			// 没有后续 `]` 时直接编译失败。
			return ConstructNegatedEmptyClass, true, 0
		}
		// `[]`：JS 是空类，Go 把 `]` 当类内字面量再找闭合括号。两边含义不同但都能编译，
		// 属于文档里的「能编译但含义不同」，不在这里拦。
		return "", false, index + 1
	}
	for index < len(source) {
		switch source[index] {
		case '\\':
			if construct, ok := escapeConstruct(source, index); ok {
				return construct, true, 0
			}
			index = skipEscape(source, index)
		case ']':
			return "", false, index + 1
		default:
			index++
		}
	}
	// 未闭合的类：交给 Go 报语法错误。
	return "", false, len(source)
}

// classClosesLater 报告 from 之后是否还有未被转义的 `]`。
//
// 它只用来区分两种写法：`[^]`（Go 无法编译）与 `[^]]`（Go 把紧跟 `[^` 的 `]` 当类内字面量、
// 由后面的 `]` 闭合，含义与 JS 不同但能编译）。后者不该判成「Go 不支持」。
func classClosesLater(source string, from int) bool {
	for index := from; index < len(source); index++ {
		switch source[index] {
		case '\\':
			index++
		case ']':
			return true
		}
	}
	return false
}

// isOctalDigit 判断字节是否八进制数字。
func isOctalDigit(c byte) bool { return c >= '0' && c <= '7' }
