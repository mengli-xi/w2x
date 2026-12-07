package filter

import (
	"errors"
	"strings"
	"unicode/utf8"

	"w2x/internal/protocol"
)

// DSL 的固定上限。全部在解析阶段、读取任何流量之前校验（ADR 0018 R25/R26）。
//
// 表达式、token、深度与谓词上限约束解析规模；重复次数、正则指令数和单字段匹配上限
// 约束进程内正则求值，并保留截断字段的三值语义。
const (
	// MaxExpressionBytes 是整个表达式的 UTF-8 字节上限。
	MaxExpressionBytes = 8 * 1024
	// MaxTokens 是 lexer 输出（不含 EOF）的 token 上限。
	MaxTokens = 256
	// MaxASTDepth 是括号嵌套深度与最终 AST 深度上限。
	MaxASTDepth = 16
	// MaxPredicates 是叶子谓词数量上限。
	MaxPredicates = 32
	// MaxRegexPredicates 是其中正则谓词的数量上限。
	MaxRegexPredicates = 8
	// MaxRegexSourceBytes 是单个正则源码（不含两侧斜杠与 flags）的字节上限。
	MaxRegexSourceBytes = 512
	// MaxRepeatCount 是 Go regexp/syntax 允许的重复次数上限，同时是嵌套重复乘积上限。
	//
	// 这不是我们挑选的值，而是 Go 解析器本身的硬上限（regexp/syntax 的 ErrInvalidRepeatSize，
	// 见 repeatIsValid 与 parseRepeat 的 1000 检查）。预扫用它来把这类输入判成
	// 「JS 合法而 Go 不支持」，而不是笼统的语法错误。
	MaxRepeatCount = 1000
	// MaxRegexInstructions 是编译后正则程序（Prog.Inst）的指令数上限，候选值 2000。
	//
	// 来源：ADR 0018 R26 要求「编译后的程序有指令数上限」但未定值，WP0 的正则基准会给出最终
	// 数值；在此之前用 2000 作为候选。它与 MaxRepeatCount 同量级：紧到能挡住
	// `(?:ab){1000}` 这类展开后上千条指令的表达式，又不至于拒绝正常业务正则。
	MaxRegexInstructions = 2000
	// FieldMatchLimitBytes 是单个字段参与匹配的最大字节数（3 MiB，与每侧正文上限一致）。
	//
	// 超出部分按「只有前缀」处理：命中仍算 true，未命中只能是 unknown（ADR 0018 R26）。
	FieldMatchLimitBytes = 3 * 1024 * 1024
)

// prefixFields 是注册的字段前缀表。字段集合固定。
var prefixFields = map[string]Field{
	"d":    FieldDomain,
	"m":    FieldMethod,
	"s":    FieldStatus,
	"reqH": FieldReqHeaders,
	"resH": FieldResHeaders,
	"reqB": FieldReqBody,
	"resB": FieldResBody,
	// b: 是 Whistle includeFilter 的请求体写法，与 reqB: 等价，保留同一个字段，
	// 让 Agent 在两层之间用同一套记忆。
	"b": FieldReqBody,
}

// prefixOrder 是前缀表中对外声明支持的固定顺序，只用于 FILTER_FIELD_UNKNOWN 的 details。
var prefixOrder = []string{"d", "m", "s", "reqH", "resH", "reqB", "resB", "b"}

// supportedPrefixes 返回受支持的字段前缀列表（新切片，调用方可以随意持有）。
func supportedPrefixes() []string {
	return append([]string(nil), prefixOrder...)
}

// Parse 只做 DSL 语法校验并返回 AST，不编译正则。
//
// DSL 的全部上限（字节、token、深度、谓词、正则条数、正则源码字节、flags）在这里校验，
// 因此调用方可以在读取任何流量之前就拿到 usage 错误。正则的 Go 语法错误、指令数上限和
// 「Go 不支持构造」由 Compile 补充判定——命令层必须走 Compile，不能只 Parse 就认为表达式可用。
// 求值同样必须使用 Compile 的返回值：Parse 的结果没有编译好的匹配器。
func Parse(source string) (*Node, error) {
	if len(source) > MaxExpressionBytes {
		return nil, limitError(LimitExpressionBytes, MaxExpressionBytes)
	}
	p := &parser{lex: lexer{source: source}}
	first, err := p.lex.read()
	if err != nil {
		return nil, err
	}
	p.lookahead = first
	root, err := p.parse()
	if err != nil {
		return nil, err
	}
	if astDepth(root) > MaxASTDepth {
		return nil, limitError(LimitASTDepth, MaxASTDepth)
	}
	return root, nil
}

// astDepth 计算 AST 的最大深度（叶子为 1）。
func astDepth(n *Node) int {
	if n.Kind == NodePredicate {
		return 1
	}
	left := astDepth(n.Left)
	if right := astDepth(n.Right); right > left {
		left = right
	}
	return left + 1
}

// balancedExpression 把同优先级的平铺列表折成平衡树。
//
// && 与 || 在固定 Kleene 真值表下可结合，平衡构造的唯一目的是让 32 条合法平铺谓词
// 不会因为左深链产生深度 32 的 AST 而被 MaxASTDepth 误拒绝。
func balancedExpression(kind NodeKind, nodes []*Node) *Node {
	if len(nodes) == 1 {
		return nodes[0]
	}
	midpoint := len(nodes) / 2
	return &Node{
		Kind:  kind,
		Left:  balancedExpression(kind, nodes[:midpoint]),
		Right: balancedExpression(kind, nodes[midpoint:]),
	}
}

// parser 是递归下降解析器：orExpr → andExpr → primary。
type parser struct {
	lex        lexer
	lookahead  token
	predicates int
	regexes    int
	parenDepth int
}

// parse 解析整个表达式，要求输入在结束时正好读完。
func (p *parser) parse() (*Node, error) {
	if p.lookahead.kind == tokenEnd {
		return nil, syntaxInvalidError()
	}
	root, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.lookahead.kind != tokenEnd {
		return nil, syntaxInvalidError()
	}
	return root, nil
}

// parseOr 解析 || 链；&& 优先级更高。
func (p *parser) parseOr() (*Node, error) {
	first, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	nodes := []*Node{first}
	for p.lookahead.kind == tokenOr {
		if err := p.advance(); err != nil {
			return nil, err
		}
		next, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, next)
	}
	return balancedExpression(NodeOr, nodes), nil
}

// parseAnd 解析 && 链。
func (p *parser) parseAnd() (*Node, error) {
	first, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	nodes := []*Node{first}
	for p.lookahead.kind == tokenAnd {
		if err := p.advance(); err != nil {
			return nil, err
		}
		next, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, next)
	}
	// 只有一条时返回原节点，避免制造无意义的单子节点。
	if len(nodes) == 1 {
		return nodes[0], nil
	}
	return balancedExpression(NodeAnd, nodes), nil
}

// parsePrimary 解析括号表达式或谓词。
func (p *parser) parsePrimary() (*Node, error) {
	switch p.lookahead.kind {
	case tokenLeftParen:
		p.parenDepth++
		if p.parenDepth > MaxASTDepth {
			return nil, limitError(LimitASTDepth, MaxASTDepth)
		}
		if err := p.advance(); err != nil {
			return nil, err
		}
		inner, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.lookahead.kind != tokenRightParen {
			return nil, syntaxInvalidError()
		}
		p.parenDepth--
		if err := p.advance(); err != nil {
			return nil, err
		}
		return inner, nil
	case tokenRightParen, tokenAnd, tokenOr:
		// 右括号或运算符出现在需要谓词的位置：空括号、悬空运算符。
		return nil, syntaxInvalidError()
	}
	return p.parsePredicate()
}

// parsePredicate 解析 [字段前缀] 模式。
func (p *parser) parsePredicate() (*Node, error) {
	field := FieldURL
	explicitField := false
	valueStart := 0
	if p.lookahead.kind == tokenField {
		prefix := p.lookahead.prefix
		known, ok := prefixFields[prefix]
		if !ok {
			return nil, fieldUnknownError(prefix)
		}
		field = known
		explicitField = true
		valueStart = p.lex.index
		if err := p.advance(); err != nil {
			return nil, p.patternError(field, valueStart, err)
		}
	}

	current := p.lookahead
	exact := field == FieldMethod || field == FieldStatus
	if current.kind != tokenPattern && current.kind != tokenRegex {
		if exact {
			// 含冒号的非法裸值可能被 lexer 拆成字段前缀，补读其余部分以报告完整原值。
			if current.kind == tokenField {
				if _, err := p.lex.readBarePattern(); err != nil {
					return nil, p.patternError(field, valueStart, err)
				}
			}
			value := ""
			if current.kind == tokenEnd || current.kind == tokenField {
				value = p.lex.source[valueStart:p.lex.index]
			}
			return nil, exactSyntaxError(field, value)
		}
		return nil, syntaxInvalidError()
	}
	valueEnd := p.lex.index
	// 非正则 method/status 的空白不能被 lexer 的 skipSpace 静默吃掉。
	leadingSpace := exact && valueStart < len(p.lex.source) && startsFilterSpace(p.lex.source[valueStart:])
	if err := p.advance(); err != nil {
		return nil, p.patternError(field, valueStart, err)
	}

	var pattern Pattern
	if current.kind == tokenRegex {
		if len(current.source) > MaxRegexSourceBytes {
			return nil, limitError(LimitRegexSource, MaxRegexSourceBytes)
		}
		if !validFlags(current.flags) {
			return nil, syntaxInvalidError()
		}
		pattern = Pattern{Kind: PatternRegex, Source: current.source, Flags: current.flags}
	} else {
		if exact {
			if leadingSpace {
				return nil, exactSyntaxError(field, p.lex.source[valueStart:valueEnd])
			}
			if p.lookahead.kind == tokenPattern || p.lookahead.kind == tokenField {
				return nil, exactSyntaxError(field, p.lex.source[valueStart:p.lex.index])
			}
			items, err := parseExactValues(field, current.value)
			if err != nil {
				return nil, err
			}
			pattern = Pattern{Kind: PatternExact, Substring: current.value, Values: items}
		} else {
			pattern = Pattern{Kind: PatternSubstring, Substring: current.value}
		}
		if !current.quoted && explicitField && hasUnsupportedRegexFlags(current.value) {
			// 有显式字段时 /pattern/g 明确表达了 regex 意图，不能静默退回子串匹配。
			return nil, syntaxInvalidError()
		}
	}

	p.predicates++
	if p.predicates > MaxPredicates {
		return nil, limitError(LimitPredicates, MaxPredicates)
	}
	if pattern.Kind == PatternRegex {
		p.regexes++
		if p.regexes > MaxRegexPredicates {
			return nil, limitError(LimitRegexPredicates, MaxRegexPredicates)
		}
	}
	return &Node{Kind: NodePredicate, Predicate: &Predicate{Field: field, Pattern: pattern}}, nil
}

// patternError 只给 method/status 的词法语法错误补字段上下文；配额错误保留原码。
func (p *parser) patternError(field Field, start int, err error) error {
	var stable *protocol.Error
	if (field == FieldMethod || field == FieldStatus) && errors.As(err, &stable) && stable.Code == CodeSyntaxInvalid {
		return exactSyntaxError(field, p.lex.source[start:p.lex.index])
	}
	return err
}

// startsFilterSpace 检查字段冒号后的首个码点，表达式运算符两侧空白仍合法。
func startsFilterSpace(value string) bool {
	r, _ := utf8.DecodeRuneInString(value)
	return isFilterSpace(r)
}

// advance 前进一个 token。
func (p *parser) advance() error {
	next, err := p.lex.read()
	if err != nil {
		return err
	}
	p.lookahead = next
	return nil
}

// tokenKind 是 lexer 输出的 token 种类。
type tokenKind uint8

const (
	tokenEnd tokenKind = iota
	tokenAnd
	tokenOr
	tokenLeftParen
	tokenRightParen
	tokenField
	tokenPattern
	tokenRegex
)

// token 是一个词法单元。同一结构承载不同种类需要的字段，避免额外的接口分配。
type token struct {
	kind tokenKind
	// prefix 只在 tokenField 上有意义。
	prefix string
	// value/quoted 只在 tokenPattern 上有意义。
	value  string
	quoted bool
	// source/flags 只在 tokenRegex 上有意义。
	source string
	flags  string
}

// lexer 把表达式切成 token。
//
// 它是纯字节扫描：ASCII 分隔符决定结构，非 ASCII 只在判断空白时按码点解码。
type lexer struct {
	source string
	index  int
	tokens int
}

// read 读取下一个 token。
func (l *lexer) read() (token, error) {
	l.skipSpace()
	if l.index >= len(l.source) {
		return token{kind: tokenEnd}, nil
	}
	if strings.HasPrefix(l.source[l.index:], "&&") {
		l.index += 2
		return l.count(token{kind: tokenAnd})
	}
	if strings.HasPrefix(l.source[l.index:], "||") {
		l.index += 2
		return l.count(token{kind: tokenOr})
	}

	switch l.source[l.index] {
	case '(':
		l.index++
		return l.count(token{kind: tokenLeftParen})
	case ')':
		l.index++
		return l.count(token{kind: tokenRightParen})
	}

	if prefix, ok := l.readFieldPrefix(); ok {
		return l.count(token{kind: tokenField, prefix: prefix})
	}

	switch l.source[l.index] {
	case '"', '\'':
		quote := l.source[l.index]
		value, err := l.readQuoted(quote)
		if err != nil {
			return token{}, err
		}
		return l.count(token{kind: tokenPattern, value: value, quoted: true})
	}

	if l.source[l.index] == '/' {
		if regex, ok := l.readRegexLiteral(); ok {
			return l.count(regex)
		}
	}

	value, err := l.readBarePattern()
	if err != nil {
		return token{}, err
	}
	return l.count(token{kind: tokenPattern, value: value})
}

// count 记录 token 数并返回该 token。EOF 是 lexer 的哨兵，不占用户配额。
func (l *lexer) count(t token) (token, error) {
	l.tokens++
	if l.tokens > MaxTokens {
		return token{}, limitError(LimitTokens, MaxTokens)
	}
	return t, nil
}

// skipSpace 跳过空白。空白集合与 JS 的 \s 一致，见 isFilterSpace。
func (l *lexer) skipSpace() {
	for l.index < len(l.source) {
		r, size := utf8.DecodeRuneInString(l.source[l.index:])
		if !isFilterSpace(r) {
			return
		}
		l.index += size
	}
}

// readFieldPrefix 识别字段前缀（形如 `reqB:`）。
//
// `https://...` 这类完整 scheme URL 必须以裸 URL 子串处理，否则「按 URL 搜索」会被
// 误判成未知字段；因此前缀后面紧跟 `//` 时不认作前缀。
func (l *lexer) readFieldPrefix() (string, bool) {
	rest := l.index
	if rest >= len(l.source) || !isASCIILetter(l.source[rest]) {
		return "", false
	}
	cursor := rest + 1
	for cursor < len(l.source) && (isASCIILetter(l.source[cursor]) || isASCIIDigit(l.source[cursor]) ||
		l.source[cursor] == '_' || l.source[cursor] == '-') {
		cursor++
	}
	if cursor >= len(l.source) || l.source[cursor] != ':' {
		return "", false
	}
	after := cursor + 1
	if strings.HasPrefix(l.source[after:], "//") {
		return "", false
	}
	prefix := l.source[rest:cursor]
	l.index = after
	return prefix, true
}

// readQuoted 读取单双引号字符串，反斜杠转义下一个字节。
func (l *lexer) readQuoted(quote byte) (string, error) {
	l.index++
	var builder strings.Builder
	for l.index < len(l.source) {
		c := l.source[l.index]
		l.index++
		if c == quote {
			return builder.String(), nil
		}
		if c == '\\' {
			if l.index >= len(l.source) {
				return "", syntaxInvalidError()
			}
			builder.WriteByte(l.source[l.index])
			l.index++
			continue
		}
		builder.WriteByte(c)
	}
	return "", syntaxInvalidError()
}

// readRegexLiteral 尝试读取 /.../flags。
//
// 识别规则：必须存在未被转义、且不在字符类里的闭合斜杠，尾部必须是
// 受支持的 flags，且其后必须是 token 边界。任一条不满足就退回裸子串，
// 所以 `/api/login` 仍然是 URL 子串而不是正则。
func (l *lexer) readRegexLiteral() (token, bool) {
	start := l.index
	escaped := false
	inClass := false
	for cursor := start + 1; cursor < len(l.source); cursor++ {
		c := l.source[cursor]
		if escaped {
			escaped = false
			continue
		}
		switch c {
		case '\\':
			escaped = true
			continue
		case '[':
			inClass = true
			continue
		case ']':
			inClass = false
			continue
		case '/':
			if inClass {
				continue
			}
		default:
			continue
		}
		flagsStart := cursor + 1
		flagsEnd := flagsStart
		for flagsEnd < len(l.source) && isASCIILetter(l.source[flagsEnd]) {
			flagsEnd++
		}
		if !isRegexBoundary(l.source, flagsEnd) {
			return token{}, false
		}
		flags := l.source[flagsStart:flagsEnd]
		if !validFlags(flags) {
			return token{}, false
		}
		l.index = flagsEnd
		return token{kind: tokenRegex, source: l.source[start+1 : cursor], flags: flags}, true
	}
	return token{}, false
}

// readBarePattern 读取裸子串：遇空白、括号、&&、|| 结束。
func (l *lexer) readBarePattern() (string, error) {
	start := l.index
	for l.index < len(l.source) {
		if strings.HasPrefix(l.source[l.index:], "&&") || strings.HasPrefix(l.source[l.index:], "||") {
			break
		}
		r, size := utf8.DecodeRuneInString(l.source[l.index:])
		if isFilterSpace(r) || r == '(' || r == ')' {
			break
		}
		l.index += size
	}
	if l.index == start {
		return "", syntaxInvalidError()
	}
	return l.source[start:l.index], nil
}

// validFlags 校验 flags：只允许 i/m/s/u，且不允许重复。
func validFlags(flags string) bool {
	seen := make(map[byte]struct{}, len(flags))
	for index := 0; index < len(flags); index++ {
		flag := flags[index]
		switch flag {
		case 'i', 'm', 's', 'u':
		default:
			return false
		}
		if _, ok := seen[flag]; ok {
			return false
		}
		seen[flag] = struct{}{}
	}
	return true
}

// hasUnsupportedRegexFlags 检查「显式字段 + 形如正则的字面量」是否带了不支持的 flags。
//
// m:/post/g 里的 g 表达的是正则意图，静默退回子串匹配会让 Agent 得不到
// 任何反馈，因此在解析阶段就报语法错误。
func hasUnsupportedRegexFlags(value string) bool {
	if !strings.HasPrefix(value, "/") {
		return false
	}
	escaped := false
	inClass := false
	for index := 1; index < len(value); index++ {
		c := value[index]
		if escaped {
			escaped = false
			continue
		}
		switch c {
		case '\\':
			escaped = true
			continue
		case '[':
			inClass = true
			continue
		case ']':
			inClass = false
			continue
		case '/':
			if inClass {
				continue
			}
		default:
			continue
		}
		flags := value[index+1:]
		return flags != "" && isASCIILetters(flags) && !validFlags(flags)
	}
	return false
}

// isRegexBoundary 判断 index 之后是否仍是 token 边界。
func isRegexBoundary(source string, index int) bool {
	if index >= len(source) {
		return true
	}
	if strings.HasPrefix(source[index:], "&&") || strings.HasPrefix(source[index:], "||") {
		return true
	}
	r, _ := utf8.DecodeRuneInString(source[index:])
	return isFilterSpace(r) || r == '(' || r == ')'
}

// isFilterSpace 报告 r 是否属于 DSL 的空白集合。
//
// DSL 空白集合与 JS 的 \s 相同，包含 U+FEFF、不包含 U+0085；
// 不能直接使用在这两个码点上不同的 Go unicode.IsSpace。
func isFilterSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ',
		'\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

// isASCIILetter 判断字节是否 ASCII 字母。
func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isASCIIDigit 判断字节是否 ASCII 数字。
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

// isASCIILetters 判断整串是否只含 ASCII 字母。
func isASCIILetters(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		if !isASCIILetter(value[index]) {
			return false
		}
	}
	return true
}
