package values

import (
	"w2x/internal/config/name"
	"w2x/internal/protocol"
)

// Values domain 的稳定错误码。
//
// details 只放稳定 reason、名字或上限值，不回显正文。
const (
	// CodeNameInvalid 表示 Value name 不满足文法或是保留的 ownership key。
	CodeNameInvalid = "VALUE_NAME_INVALID"
	// CodeInputInvalid 表示 Value 正文不是严格 UTF-8 或含 NUL。
	CodeInputInvalid = "VALUE_INPUT_INVALID"
	// CodeLimitExceeded 表示某项 Values domain 容量超限。
	CodeLimitExceeded = "VALUE_LIMIT_EXCEEDED"
	// CodeAlreadyExists 表示 add 的目标 name 已存在。
	CodeAlreadyExists = "VALUE_ALREADY_EXISTS"
	// CodeNotFound 表示 update/remove/show 的目标 name 不存在。
	CodeNotFound = "VALUE_NOT_FOUND"
)

// Value 输入非法时的稳定 reason。
const (
	// InputReasonInvalidUTF8 表示正文不是严格 UTF-8（含未配对的 UTF-8 编码代理项）。
	InputReasonInvalidUTF8 = "invalid-utf8"
	// InputReasonNUL 表示正文含 NUL。
	InputReasonNUL = "nul"
)

// nameInvalidError 构造 Value name 非法错误。
func nameInvalidError() *protocol.Error {
	return name.ValueNameInvalidError()
}

// inputInvalidError 构造 Value 正文非法错误。
func inputInvalidError(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, CodeInputInvalid, "Value input is invalid",
		protocol.Object{"reason": reason})
}

// limitError 构造 Values domain 容量超限错误。
func limitError(limit string, maximum int) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, CodeLimitExceeded, "Value limit exceeded",
		protocol.Object{"limit": limit, "maximum": maximum})
}

// alreadyExistsError 构造 add 的重复 name 错误。
func alreadyExistsError(valueName string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeAlreadyExists, "Value already exists",
		protocol.Object{"name": valueName})
}

// notFoundError 构造缺失 name 错误。
func notFoundError(valueName string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeNotFound, "Value does not exist",
		protocol.Object{"name": valueName})
}
