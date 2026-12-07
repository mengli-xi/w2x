package filter

import "w2x/internal/protocol"

// 过滤相关的稳定错误码。Agent 依赖 code 而不是错误文本。
//
// 前三类（语法、字段、上限）是 usage/exit 2：表达式本身写错了，重试同样的参数没有意义。
// FILTER_EVALUATION_TIMEOUT 是 operational/exit 1：表达式合法，只是没在预算内算完。
const (
	// CodeSyntaxInvalid 表示表达式/字段文法非法、regex flags 非法或 Go 编译失败。
	CodeSyntaxInvalid = "FILTER_SYNTAX_INVALID"
	// CodeFieldUnknown 表示前缀不在注册字段表里。
	CodeFieldUnknown = "FILTER_FIELD_UNKNOWN"
	// CodeLimitExceeded 表示某一项固定上限被突破。
	CodeLimitExceeded = "FILTER_LIMIT_EXCEEDED"
	// CodeRegexUnsupported 表示确定的「JS 合法而 Go 不支持」构造。
	CodeRegexUnsupported = "FILTER_REGEX_UNSUPPORTED"
	// CodeEvaluationTimeout 表示求值没在调用方给出的截止内完成。
	CodeEvaluationTimeout = "FILTER_EVALUATION_TIMEOUT"
)

// 上限名。作为 FILTER_LIMIT_EXCEEDED 的 details.limit 输出，
// Agent 可以据此判断该缩短哪一部分。
const (
	LimitExpressionBytes = "filterBytes"
	LimitTokens          = "tokens"
	LimitASTDepth        = "astDepth"
	LimitPredicates      = "predicates"
	LimitRegexPredicates = "regexPredicates"
	LimitRegexSource     = "regexSourceBytes"
	LimitRegexInst       = "regexInstructions"
)

// 预扫判定出的「Go 不支持构造」类别。details.construct 只输出这些固定值，
// 不回显正则源码：源码里可能含 Token、Cookie 或业务字面量（ADR 0014）。
const (
	// ConstructLookahead 是 (?= / (?!。
	ConstructLookahead = "lookahead"
	// ConstructLookbehind 是 (?<= / (?<!。
	ConstructLookbehind = "lookbehind"
	// ConstructBackreference 是 \1..\9 与 \k<name>。
	ConstructBackreference = "backreference"
	// ConstructAtomicGroup 是 (?>。
	ConstructAtomicGroup = "atomic-group"
	// ConstructUnicodeEscape 是 \uXXXX 与 \u{...}。
	ConstructUnicodeEscape = "unicode-escape"
	// ConstructControlEscape 是 \cX。
	ConstructControlEscape = "control-escape"
	// ConstructEndTextEscape 是 \Z。
	ConstructEndTextEscape = "escape-end-text"
	// ConstructEscapeE 是 \e。
	ConstructEscapeE = "escape-e"
	// ConstructNegatedEmptyClass 是 [^]。
	ConstructNegatedEmptyClass = "negated-empty-class"
	// ConstructRepeatLimit 是 {n} 超过 1000，或嵌套重复乘积超过 1000。
	ConstructRepeatLimit = "repeat-limit"
	// ConstructUnicodeProperty 是 \p{Name=Value} / \P{Name=Value}：ES 的 u 模式支持属性赋值，
	// Go 只接受 \p{Greek}、\p{L} 这类不带 `=` 的属性名。
	ConstructUnicodeProperty = "unicode-property"
	// ConstructIdentityEscape 是 \8、\9 与后面不是 `<` 的 \k：JS（Annex B）把反斜杠当字面量
	// 前缀，Go 直接拒绝这些转义。
	ConstructIdentityEscape = "identity-escape"
)

// syntaxInvalidError 构造表达式语法非法错误。details 为空：不回显输入片段。
func syntaxInvalidError() *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, CodeSyntaxInvalid, "Filter syntax is invalid", nil)
}

// exactSyntaxError 给出 method/status 的字段文法与原值，不静默退回子串。
func exactSyntaxError(field Field, value string) *protocol.Error {
	expected := "comma-separated HTTP method tokens (RFC 9110 tchar), no empty items or whitespace; e.g. m:post or m:get,post"
	if field == FieldStatus {
		expected = "comma-separated three-digit codes or Nxx (N=1..9, x case-insensitive), no empty items or whitespace; e.g. s:500 or s:4xx,500"
	}
	return protocol.NewError(protocol.CategoryUsage, CodeSyntaxInvalid, "Filter field pattern is invalid",
		protocol.Object{"field": string(field), "value": value, "expected": expected})
}

// fieldUnknownError 构造未知字段前缀错误。
//
// details 带上字段名与受支持的前缀列表，Agent 不需要猜就能改写表达式。
func fieldUnknownError(prefix string) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, CodeFieldUnknown, "Unknown Filter field prefix",
		protocol.Object{"field": prefix, "supported": supportedPrefixes()})
}

// limitError 构造上限错误。
func limitError(limit string, maximum int) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, CodeLimitExceeded, "Filter limit exceeded",
		protocol.Object{"limit": limit, "maximum": maximum})
}

// evaluationTimeoutError 构造求值超时错误。
//
// 两条路径共用同一份错误：ctx 截止（cause 是 context 的错误，保留在链上便于调用方 errors.Is）
// 与累计求值预算用尽（cause 为 nil）。Agent 看到的 code、message 与退出码相同，因为恢复动作
// 相同（缩小过滤式、改用子串或下推）。
func evaluationTimeoutError(cause error) *protocol.Error {
	const message = "Filter evaluation timed out"
	if cause == nil {
		return protocol.NewError(protocol.CategoryOperational, CodeEvaluationTimeout, message, nil)
	}
	return protocol.Wrap(cause, protocol.CategoryOperational, CodeEvaluationTimeout, message, nil)
}

// regexUnsupportedError 构造「Go 不支持构造」错误。
//
// details 只给固定类别，必要时附 Go 的重复次数上限，不回显正则源码。
func regexUnsupportedError(construct string) *protocol.Error {
	details := protocol.Object{"construct": construct}
	if construct == ConstructRepeatLimit {
		details["maximum"] = MaxRepeatCount
	}
	return protocol.NewError(protocol.CategoryUsage, CodeRegexUnsupported,
		"Filter regex uses a construct Go does not support", details)
}
