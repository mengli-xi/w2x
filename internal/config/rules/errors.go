package rules

import (
	"w2x/internal/config/name"
	"w2x/internal/protocol"
)

// Rule/Value 定义在进程内的稳定错误码。
//
// Agent 依赖 code 而不是错误文本；details 只放稳定 reason、字段名或上限值，
// 不回显完整正文。
const (
	// CodeNameInvalid 表示 Rule name 不满足固定文法。
	CodeNameInvalid = "RULE_NAME_INVALID"
	// CodeValueInvalid 表示 Rule value 规范化后仍不可用。
	CodeValueInvalid = "RULE_VALUE_INVALID"
	// CodeLimitExceeded 表示某项 domain 容量超限。
	CodeLimitExceeded = "RULE_LIMIT_EXCEEDED"
	// CodeAlreadyExists 表示 add 的目标 name 已存在。
	CodeAlreadyExists = "RULE_ALREADY_EXISTS"
	// CodeNotFound 表示 update/remove 的目标 name 不存在。
	CodeNotFound = "RULE_NOT_FOUND"
)

// Rule value 非法时的稳定 reason。
const (
	// ValueReasonBlank 表示规范化后只含空白。
	ValueReasonBlank = "blank"
	// ValueReasonNUL 表示正文含 NUL。
	ValueReasonNUL = "nul"
	// ValueReasonManagedMarker 表示某一行以 w2x managed marker 开头。
	ValueReasonManagedMarker = "managed-marker"
	// ValueReasonInvalidUTF8 表示正文不是严格 UTF-8。
	//
	// Go 字符串可以携带非法字节，而节点和 Whistle 只接受 UTF-8，必须显式拒绝。
	ValueReasonInvalidUTF8 = "invalid-utf8"
)

// apply JSON 非法时的稳定 reason。
const (
	// ApplyReasonDuplicateKey 表示同一对象里重复出现 rule name。
	ApplyReasonDuplicateKey = "duplicate-key"
	// ApplyReasonInvalidUTF8 表示文件不是严格 UTF-8。
	ApplyReasonInvalidUTF8 = "invalid-utf8"
	// ApplyReasonInvalidJSON 表示不是单个精确 JSON object，或存在尾随内容。
	ApplyReasonInvalidJSON = "invalid-json"
	// ApplyReasonNonStringValue 表示某个 value 不是 JSON string。
	ApplyReasonNonStringValue = "non-string-value"
)

// nameInvalidError 构造 Rule name 非法错误。
func nameInvalidError() *protocol.Error {
	return name.RuleNameInvalidError()
}

// valueInvalidError 构造 Rule value 非法错误。
func valueInvalidError(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, CodeValueInvalid, "Rule value is invalid",
		protocol.Object{"reason": reason})
}

// applyInvalidError 构造 apply JSON 非法错误。
//
// 输入文件结构不是额外的 Rules public code，因此沿用 CLI_ARGUMENT_INVALID；精确 reason 只用于
// 诊断与测试，不改变退出码。
func applyInvalidError(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid, "Rules JSON is invalid",
		protocol.Object{"reason": reason})
}

// limitError 构造 domain 容量超限错误。
func limitError(limit string, maximum int) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, CodeLimitExceeded, "Rule limit exceeded",
		protocol.Object{"limit": limit, "maximum": maximum})
}

// alreadyExistsError 构造 add 的重复 name 错误。
func alreadyExistsError(ruleName string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeAlreadyExists, "Rule already exists",
		protocol.Object{"name": ruleName})
}

// notFoundError 构造 update/remove 的缺失 name 错误。
func notFoundError(ruleName string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeNotFound, "Rule does not exist",
		protocol.Object{"name": ruleName})
}
