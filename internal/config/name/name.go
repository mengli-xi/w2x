// Package name 定义 Rules、Values、Record 共用的名称文法与对外错误。
//
// 名称同时进入持久化路径、managed marker 与 Whistle value key，因此这里只做逐字节校验，绝不
// 做 lowercase、NFC、trim 或替换：任何“自动修正”都会让用户输入、revision 内容和运行时正文
// 不再是同一个名字。本包不负责名字是否存在、是否重复或是否被引用。
package name

import (
	"regexp"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

const (
	// RuleNamePattern 是 Rule/Value logical name 的唯一文法：长度 1–64，首尾为小写 ASCII
	// 字母或数字，中间额外允许 `.`、`_`、`-`。Value 名字沿用同一文法。
	RuleNamePattern = `^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`
	// RecordNamePattern 是 Record name 的文法；它同时是单段路径 identity，因此不允许 `.`、
	// `_` 和 `-`。
	RecordNamePattern = `^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`
	// ReservedValueName 是 Session ownership proof 的保留 value key，永远不能作为 w2x Value。
	ReservedValueName = "w2x.identity"
)

var ruleNamePattern = regexp.MustCompile(RuleNamePattern)

// ValidRuleName 判断 name 是否满足 Rule/Value logical name 文法。
//
// 它不排除 `w2x.identity`；Value 的保留名检查由 Values domain 负责，因为 Rule 允许这个字面名
// 作为普通 rules（只有相对值引用会把它留给 Whistle 原生语义）。
func ValidRuleName(value string) bool {
	return ruleNamePattern.MatchString(value)
}

// ValidRecordName 判断 name 是否可以作为 Record identity。
//
// 字节规则由 `storage.IsRecordName` 统一提供：Record name 同时是 `records/<name>` 的单段路径
// identity，与 session name 共用同一份判据；UUID v4 形状即使满足字符文法也返回 false，因为没有
// 不可变 Record identity 可以对应它。
func ValidRecordName(value string) bool {
	return storage.IsRecordName(value)
}

// RuleNameInvalidError 构造 Rule name 的稳定 usage 错误。
func RuleNameInvalidError() *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, "RULE_NAME_INVALID", "Rule name is invalid",
		protocol.Object{"pattern": RuleNamePattern})
}

// ValueNameInvalidError 构造 Value name 的稳定 usage 错误。
//
// details 同时给出保留名，Agent 才能区分“文法写错”和“用了 ownership proof 的 key”。
func ValueNameInvalidError() *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, "VALUE_NAME_INVALID", "Value name is invalid",
		protocol.Object{"pattern": RuleNamePattern, "reserved": ReservedValueName})
}

// RecordNameInvalidError 构造 Record name 的稳定 usage 错误。
func RecordNameInvalidError() *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, "RECORD_NAME_INVALID", "Record name is invalid",
		protocol.Object{"pattern": RecordNamePattern})
}
