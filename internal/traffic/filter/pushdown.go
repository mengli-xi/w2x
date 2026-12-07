package filter

import "strings"

// 下推被拒绝时的稳定原因码，进入 search summary，说明「为什么这次没有先交给 Whistle 过滤」。
const (
	// ReasonDisjunction 表示过滤条件里只有析取分支：不能从 || 里取必要条件。
	ReasonDisjunction = "disjunction"
	// ReasonRegexPattern 表示 URL/域名条件只有正则，无法转成子串条件。
	ReasonRegexPattern = "regex-pattern"
	// ReasonEmptyNeedle 表示 URL/域名条件是空串或纯空白，下推等于不过滤。
	ReasonEmptyNeedle = "empty-needle"
	// ReasonCaseFolding 表示条件里没有「Go 与 JS 小写折叠一致」的片段，见 stableNeedle。
	ReasonCaseFolding = "case-folding"
	// ReasonNoURLSubstring 表示过滤里根本没有 url/domain 的子串条件。
	ReasonNoURLSubstring = "no-url-substring"
)

// Pushdown 描述本次过滤能否把一部分条件交给 Whistle 的 `url=` 参数。
//
// 只在能证明「Whistle 命中集合是 w2x 命中集合的超集」时下推：Whistle 侧是小写子串匹配并额外
// 匹配 encodeURIComponent 形式（data-server.js 的 checkHeader），因此子串条件在 Whistle 那边
// 只会更宽；w2x 侧仍然对每条候选完整求值，不会因为下推而改变判定标准（ADR 0018）。
type Pushdown struct {
	// Applied 表示是否真的下推。
	Applied bool
	// URL 是要交给 Whistle `url=` 参数的小写 ASCII 子串；Applied 为 false 时为空。
	URL string
	// Field 是这条子串来自哪个字段（url 或 domain），用于 summary 和排障。
	Field Field
	// Reason 是 Applied 为 false 时的稳定原因码。
	Reason string
}

// pushCandidate 是一条可以下推的必要条件。
type pushCandidate struct {
	field  Field
	needle string
}

// pushCollection 是遍历 AST 时收集到的下推事实。
type pushCollection struct {
	candidates []pushCandidate
	// disjunction 表示遇到过析取分支：那条分支不能提供必要条件。
	disjunction bool
	// sawURLRegex 表示见过 url/domain 的正则条件。
	sawURLRegex bool
	// sawEmpty 表示见过空的 url/domain 子串条件。
	sawEmpty bool
	// sawUnstable 表示见过无法安全折叠的 url/domain 子串条件。
	sawUnstable bool
}

// extractPushdown 从 AST 里提取一条可以交给 Whistle 的 URL 必要条件。
//
// 规则：只沿合取（&&）分支收集 url/domain 的子串条件，并从中挑最长的一条。
// 合取里的每个条件都成立才可能命中，所以任意一条都是整个表达式的必要条件；
// 含 || 时任一分支都可能命中，取单个条件会漏，因此那条分支不下推。
func extractPushdown(root *Node) Pushdown {
	collected := collectPushCandidates(root)
	if len(collected.candidates) > 0 {
		best := collected.candidates[0]
		for _, candidate := range collected.candidates[1:] {
			// 同样长度时保留先出现的，保证结果只由 AST 决定。
			if len(candidate.needle) > len(best.needle) {
				best = candidate
			}
		}
		return Pushdown{Applied: true, URL: best.needle, Field: best.field}
	}
	switch {
	case collected.disjunction:
		return Pushdown{Reason: ReasonDisjunction}
	case collected.sawURLRegex:
		return Pushdown{Reason: ReasonRegexPattern}
	case collected.sawEmpty:
		return Pushdown{Reason: ReasonEmptyNeedle}
	case collected.sawUnstable:
		return Pushdown{Reason: ReasonCaseFolding}
	default:
		return Pushdown{Reason: ReasonNoURLSubstring}
	}
}

// collectPushCandidates 递归收集合取分支里的下推候选。
func collectPushCandidates(n *Node) pushCollection {
	if n == nil {
		return pushCollection{}
	}
	switch n.Kind {
	case NodeOr:
		// 析取本身不能当必要条件；整条分支放弃。
		return pushCollection{disjunction: true}
	case NodeAnd:
		left := collectPushCandidates(n.Left)
		right := collectPushCandidates(n.Right)
		return pushCollection{
			candidates:  append(left.candidates, right.candidates...),
			disjunction: left.disjunction || right.disjunction,
			sawURLRegex: left.sawURLRegex || right.sawURLRegex,
			sawEmpty:    left.sawEmpty || right.sawEmpty,
			sawUnstable: left.sawUnstable || right.sawUnstable,
		}
	}
	predicate := n.Predicate
	if predicate == nil {
		return pushCollection{}
	}
	if predicate.Field != FieldURL && predicate.Field != FieldDomain {
		// 只有 url 与 domain 能表达成 Whistle 的 url= 子串条件：
		// 过滤 DSL 没有 IP 字段，reqH: 的「所有 header 行拼起来」与 Whistle 的按名查值不等价。
		return pushCollection{}
	}
	if predicate.Pattern.Kind == PatternRegex {
		return pushCollection{sawURLRegex: true}
	}
	if strings.TrimSpace(predicate.Pattern.Substring) == "" {
		return pushCollection{sawEmpty: true}
	}
	needle := stableNeedle(predicate.Pattern.Substring)
	if needle == "" {
		return pushCollection{sawUnstable: true}
	}
	return pushCollection{candidates: []pushCandidate{{field: predicate.Field, needle: needle}}}
}

// unstableNeedleByte 是「Go 与 JS 小写折叠结果不同」且能出现在 URL 里的字符。
//
// 已知差异只有 U+0130（İ）：Go 的 unicode.ToLower 折成 'i'，而 JS toLowerCase 折成
// "i" + U+0307。于是 URL 里的 İ 会让 w2x 命中 'i'，而 Whistle 的小写文本里没有 'i'，
// 下推就会漏掉这条请求。其它非 ASCII 码点不会折成 ASCII，非 ASCII 的针本身也不安全
// （希腊大写 Σ 的词尾规则会给出 'ς'），因此只保留不含 'i' 的 ASCII 片段。
const unstableNeedleByte = 'i'

// stableNeedle 从子串条件里取出一段可以安全交给 Whistle 的小写 ASCII 片段。
//
// 命中原针必然命中它的每一段，所以取最长的一段既保住「Whistle 命中集合是超集」的性质，
// 又尽量保留选择性（URL 里的 "api.example.com" 仍会下推 ".example.com"）。
// 全部片段都为空时返回 ""，调用方据此不下推。
func stableNeedle(value string) string {
	lowered := strings.ToLower(value)
	best := ""
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		// Whistle 会对 url 参数做 trim，两侧空白不可能参与比较；
		// 去掉后仍是被原针包含的片段，不影响超集性质。
		if segment := strings.TrimSpace(lowered[start:end]); len(segment) > len(best) {
			best = segment
		}
		start = -1
	}
	for index := 0; index < len(lowered); index++ {
		c := lowered[index]
		if c < 0x80 && c != unstableNeedleByte {
			if start < 0 {
				start = index
			}
			continue
		}
		flush(index)
	}
	flush(len(lowered))
	return best
}
