// Package managed 生成 w2x 自有 Whistle managed list 的完整正文。
//
// 它是 (RuleSet, ValueSet, scope) 的纯函数，不访问 Whistle、不读持久化状态，也不把 Whistle
// 正文反向解析成 RuleSet。任何空行、marker、排序、fence 或最终换行差异都属于 exact drift；
// 调用方用 EqualBody 对 read-back 做字节级比较，而不是做宽松解析。
//
// Session 与 Record 是两份独立正文：Session 固定带 HTTPS intercept 基线，Record 不带；两者
// 的同名 Value 通过不同 physical key 隔离，互不影响。
package managed

import (
	"sort"
	"strings"
	"unicode/utf8"

	"w2x/internal/config"
	"w2x/internal/config/name"
	"w2x/internal/config/rules"
	"w2x/internal/config/text"
	"w2x/internal/config/values"
	"w2x/internal/whistle/control"
)

// RenderSessionBody 生成 Session managed list 的完整正文。
//
// 正文以 HTTPS runtime 基线开头：managed storage 不选择 Whistle Default rules，因此 Session
// 必须自行启用 HTTPS tunnel 解密。基线直接引用 whistle/control 的常量而不是复制字面量，保证
// 握手 preflight 与物化正文判断的是同一个基线。基线不属于 canonical RuleSet，也不会出现在
// rules list/show 中；空 RuleSet 与空 ValueSet 的 Session 正文就是基线本身。
func RenderSessionBody(ruleSet rules.Set, valueSet values.Set) (string, error) {
	content, err := renderCombined(ruleSet, valueSet, values.SessionScope())
	if err != nil {
		return "", err
	}
	if content == "" {
		return control.HTTPSInterceptBaseline, nil
	}
	return control.HTTPSInterceptBaseline + "\n" + content, nil
}

// RenderRecordBody 生成 active Record managed list 的完整正文。
//
// Record 局部列表高于 Session 基线，因此它不包含 `* enable://intercept`；idle Record 永远不应
// 调用本函数物化。recordName 进入 Value physical key（marker 仍用 logical name），非法名字在
// 生成任何字节之前就会失败。
func RenderRecordBody(ruleSet rules.Set, valueSet values.Set, recordName string) (string, error) {
	scope, err := values.RecordScope(recordName)
	if err != nil {
		return "", err
	}
	return renderCombined(ruleSet, valueSet, scope)
}

// EqualBody 判断 Whistle read-back 正文是否与期望渲染逐字节相同。
//
// 这里刻意不做 trim、换行归一化或语义比较：managed list 的完整正文就是物化契约，任何差异都是
// drift。它不尝试把 actual 反向解析成 RuleSet，因为 Whistle 的正文不是 canonical 权威源。
func EqualBody(actual string, expected string) bool {
	return actual == expected
}

// renderCombined 渲染 Rules 与 Values 共享的正文骨架。
//
// 两个子正文都以 LF 结尾；拼接时再插入一个 LF，保证 block 之间恰好一个空行。Rules 始终在前、
// Values 在后；Rules 按生效顺序，Values 按逻辑 name 升序。
func renderCombined(ruleSet rules.Set, valueSet values.Set, scope values.Scope) (string, error) {
	canonicalRules, err := rules.Canonicalize(ruleSet)
	if err != nil {
		return "", err
	}
	canonicalValues, err := values.Canonicalize(valueSet)
	if err != nil {
		return "", err
	}
	ruleBody, err := renderRules(canonicalRules, scope)
	if err != nil {
		return "", err
	}
	valueBody, err := renderValues(canonicalValues, scope)
	if err != nil {
		return "", err
	}
	switch {
	case ruleBody == "":
		return valueBody, nil
	case valueBody == "":
		return ruleBody, nil
	default:
		return ruleBody + "\n" + valueBody, nil
	}
}

// renderRules 渲染全部 Rule block。
//
// 排序按层与相对优先级降序、写入序号升序，不依赖名称或 map 迭代顺序。
// block 之间一个空行、正文末尾一个 LF 都属于 exact render contract。
func renderRules(ruleSet rules.Set, scope values.Scope) (string, error) {
	if len(ruleSet.Rules) == 0 {
		return "", nil
	}
	layer := rules.LayerSession
	if scope.Kind() == values.ScopeRecord {
		layer = rules.LayerRecord
	}
	sorted := rules.EffectiveRules(ruleSet, layer)
	blocks := make([]string, 0, len(sorted))
	for _, rule := range sorted {
		block, err := renderRuleBlock(rule, scope)
		if err != nil {
			return "", err
		}
		blocks = append(blocks, block)
	}
	return strings.Join(blocks, "\n\n") + "\n", nil
}

// renderRuleBlock 渲染单个 Rule block。
//
// Rule value 末尾的 LF 属于用户内容；end marker 前始终再写一个结构性 LF，避免吞掉 trailing
// blank line。
func renderRuleBlock(rule rules.Rule, scope values.Scope) (string, error) {
	expanded, err := expandRelativeValueReferences(rule.Value, scope)
	if err != nil {
		return "", err
	}
	return config.ManagedMarkerPrefix + "rule name=" + rule.Name + "\n" +
		expanded + "\n" +
		config.ManagedMarkerPrefix + "end name=" + rule.Name, nil
}

// renderValues 渲染全部 file-local Value block。
func renderValues(valueSet values.Set, scope values.Scope) (string, error) {
	if len(valueSet.Values) == 0 {
		return "", nil
	}
	sorted := append([]values.Value(nil), valueSet.Values...)
	sort.Slice(sorted, func(left, right int) bool {
		return sorted[left].Name < sorted[right].Name
	})
	blocks := make([]string, 0, len(sorted))
	for _, item := range sorted {
		block, err := renderValueBlock(item, scope)
		if err != nil {
			return "", err
		}
		blocks = append(blocks, block)
	}
	return strings.Join(blocks, "\n\n") + "\n", nil
}

// renderValueBlock 渲染一个 Whistle 多行内嵌 Value。
//
// marker 使用 logical name 便于人类在 Whistle UI 中识别；真正的 Whistle key 使用不带花括号的
// scope-qualified physical name。fence 长度取“最长连续反引号 run + 1”且至少 3，保证 Value
// 内容无论包含多少反引号都不会与内嵌边界冲突。
func renderValueBlock(item values.Value, scope values.Scope) (string, error) {
	key, err := scope.PhysicalKey(item.Name)
	if err != nil {
		return "", err
	}
	fence := strings.Repeat("`", maxInt(3, longestBacktickRun(item.Value)+1))
	return config.ManagedMarkerPrefix + "value name=" + item.Name + "\n" +
		fence + " " + key + "\n" +
		item.Value + "\n" +
		fence + "\n" +
		config.ManagedMarkerPrefix + "end-value name=" + item.Name, nil
}

// longestBacktickRun 返回正文中最长连续反引号 run 的长度。
func longestBacktickRun(value string) int {
	longest := 0
	current := 0
	for _, r := range value {
		if r == '`' {
			current++
			if current > longest {
				longest = current
			}
			continue
		}
		current = 0
	}
	return longest
}

// maxInt 返回两个整数中较大者。
func maxInt(left, right int) int {
	if left > right {
		return left
	}
	return right
}

// expandRelativeValueReferences 把 Rule 正文里的相对值引用 `{name}` 展开成 scope-qualified
// physical key。
//
// 展开叠两层判据，缺一不可。第一层是位置：只在 Whistle 自己会取 value key 的地方展开，见
// valueKeyStart。模式段和 filter 一个字节都不碰——正则量词 `\w{8}`、`\d{3}`、`{2,5}` 就活在
// 那里，无位置的全文扫描会让规则静默失配。第二层是值名文法：key 候选还得是 Rule name
// grammar 的裸名，挡住算子位置上的绝对路径 `reqScript://{/Users/.../req.js}`、内联 JSON、
// 已限定的 `{w2x:record:...}`、空/不配对/嵌套花括号。
//
// 展开不查 ValueSet：值存不存在都展开，否则一条没被编辑过的 Rule 会因为别处增删 Value 而改变
// 含义。展开只发生在渲染这一刻，canonical RuleSet 仍是用户写的原文；因此“按 canonical 重渲染
// 再与 read-back 比较”的 drift 合同不变。
func expandRelativeValueReferences(value string, scope values.Scope) (string, error) {
	if !strings.Contains(value, "{") {
		return value, nil
	}
	// Whistle DSL 按行解析，逐行展开可以让某一行的不配对花括号不影响其他行。
	lines := strings.Split(value, "\n")
	for index, line := range lines {
		expanded, err := expandLineReferences(line, scope)
		if err != nil {
			return "", err
		}
		lines[index] = expanded
	}
	return strings.Join(lines, "\n"), nil
}

// expandLineReferences 先按 Whistle 的 COMMENT_RE（`#` 起到行尾）切掉注释尾巴。
//
// 注释里的字节原样输出，只有 `#` 之前的代码段才分词展开。canonical Rule value 已把 CR 折成
// LF，行内不会再有 CR，因此这里只处理到行尾。
func expandLineReferences(line string, scope values.Scope) (string, error) {
	comment := strings.IndexByte(line, '#')
	if comment == -1 {
		return expandCodeSegment(line, scope)
	}
	code, err := expandCodeSegment(line[:comment], scope)
	if err != nil {
		return "", err
	}
	return code + line[comment:], nil
}

// expandCodeSegment 按 Whistle 的 `split(/\s+/)` 切 token，空白逐字节抄回去。
//
// 绝不使用 `split + join(' ')` 之类会归一化 Tab、连续空格与行尾空白的写法：Rule 正文是用户
// 内容，展开只替换该替换的那一段。
func expandCodeSegment(segment string, scope values.Scope) (string, error) {
	var builder strings.Builder
	builder.Grow(len(segment))
	index := 0
	for index < len(segment) {
		r, size := utf8.DecodeRuneInString(segment[index:])
		if text.IsWhitespace(r) {
			builder.WriteString(segment[index : index+size])
			index += size
			continue
		}
		start := index
		for index < len(segment) {
			r, size = utf8.DecodeRuneInString(segment[index:])
			if text.IsWhitespace(r) {
				break
			}
			index += size
		}
		expanded, err := expandToken(segment[start:index], scope)
		if err != nil {
			return "", err
		}
		builder.WriteString(expanded)
	}
	return builder.String(), nil
}

// expandToken 复刻 Whistle 的 getKey：key 是第 1 位到该 token 里最后一个 `}` 之间的内容
// （lastIndexOf，且下标必须大于 1，所以 `{}` 不成立）。花括号之后的尾巴逐字节保留。
func expandToken(token string, scope values.Scope) (string, error) {
	keyStart := valueKeyStart(token)
	if keyStart == -1 {
		return token, nil
	}
	closeIndex := strings.LastIndexByte(token, '}')
	if closeIndex-keyStart <= 1 {
		return token, nil
	}
	candidate := token[keyStart+1 : closeIndex]
	if !isRelativeValueReference(candidate) {
		return token, nil
	}
	key, err := scope.PhysicalKey(candidate)
	if err != nil {
		return "", err
	}
	return token[:keyStart] + "{" + key + "}" + token[closeIndex+1:], nil
}

// valueKeyStart 定位该 token 里 Whistle 会取 value key 的那个 `{`，没有就返回 -1。
//
// 两种位置都来自 Whistle 自己：整块是 `{非空白}` 的 token 被 formatShorthand 的 VALUE_KEY_RE
// 补成 `file://{X}`；其余 token 由 resolveValue 取第一个 `://` 之后的部分，花括号必须紧跟其后。
//
// 剩下的 token 是模式或 filter，Whistle 根本不会对它取 key，因此不碰。正则量词只出现在那里：
// `\w{8}` 黏在被量化的原子上，绝不会自成一个 token，所以 shorthand 那一支不会把量词卷进来。
//
// 判据只看 token 本身，因此有一条已知缝：模式 token 自带 `://` 且紧跟 `{` 时会落进算子分支
// （`http://{engine.json}/x`）。Whistle 的 isPattern 判它是模式、getKey 不作用于它，w2x 会多
// 展开一次。这里按当前行为保留、不修：host 位置带 `{` 的规则改写前后都永远匹配不上，可观察
// 行为完全一样；要修就得假设“模式在第几个 token”，而 Whistle 两种 token 顺序都收。
func valueKeyStart(token string) int {
	if isValueKeyShorthand(token) {
		return 0
	}
	protocolIndex := strings.Index(token, "://")
	if protocolIndex == -1 {
		return -1
	}
	position := protocolIndex + 3
	if position < len(token) && token[position] == '{' {
		return position
	}
	return -1
}

// isValueKeyShorthand 复刻 Whistle `lib/rules/rules.js` 的 `VALUE_KEY_RE`：`^\{\S+\}$`。
//
// `\S` 使用与 JS `\s` 互补的判据，不能换成 ASCII-only 判断，否则含 NBSP 的 token 会在两处被
// 切成不同形状。
func isValueKeyShorthand(token string) bool {
	if len(token) < 3 || token[0] != '{' || token[len(token)-1] != '}' {
		return false
	}
	for _, r := range token[1 : len(token)-1] {
		if text.IsWhitespace(r) {
			return false
		}
	}
	return true
}

// isRelativeValueReference 判断 key 候选是否是应展开的裸值名。
func isRelativeValueReference(candidate string) bool {
	// `w2x.identity` 是 Session ownership proof 的保留 key，永远不可能是 w2x Value，交给
	// Whistle 原生语义。
	if candidate == name.ReservedValueName {
		return false
	}
	// 文法本身就挡住了花括号：name grammar 的字符集只有小写字母、数字和 `._-`，嵌套花括号
	// 进不来。
	return name.ValidRuleName(candidate)
}
