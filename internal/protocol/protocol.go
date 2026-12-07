// Package protocol 定义 w2x 对外输出协议：envelope、NDJSON 事件、稳定错误和退出码映射。
//
// 它只描述“输出长什么样”，不负责参数解析、业务逻辑或终端以外的 IO。所有命令共用这一套形状，
// Agent 依赖字段顺序和 code 做判断，改动这里等于改公共接口。
package protocol

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Version 是 envelope 和 NDJSON 事件的固定协议版本。
const Version = 1

// Category 是机器可读的错误分类，退出码只由它决定。
type Category string

const (
	CategoryUsage       Category = "usage"
	CategoryOperational Category = "operational"
	CategoryInternal    Category = "internal"
	CategoryOutput      Category = "output"
)

// 进程退出码。正常 timeout 这类“事实结果”也走 ExitOK，由 data 表达。
const (
	ExitOK      = 0
	ExitFailure = 1
	ExitUsage   = 2
)

// ExitCode 把错误分类映射为退出码：usage 为 2，其余失败为 1。
func (c Category) ExitCode() int {
	if c == CategoryUsage {
		return ExitUsage
	}
	return ExitFailure
}

// Descriptor 是命令的稳定身份。DataVersion 随该命令 data 形状变化递增。
type Descriptor struct {
	ID          string `json:"id"`
	DataVersion int    `json:"dataVersion"`
}

// Object 是协议里的 JSON 对象。details、meta 都用它，保证序列化时永远是对象而不是 null。
type Object map[string]any

// Error 是对外的稳定错误，同时实现 Go error，供各层直接返回。
//
// 不携带 stack 或原始底层错误文本；Details 只放可以安全公开的上下文。
// cause 只在进程内用于 errors.Is/As，不进入输出。
//
// Hints 由 envelope 顶层的 hints 数组承载，因此不参与 error 对象的 JSON，避免同一份建议出现两次。
type Error struct {
	Category Category `json:"category"`
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	Details  Object   `json:"details"`
	Hints    []Hint   `json:"-"`
	cause    error
}

// NewError 构造一个稳定错误。details 为 nil 时输出空对象。
func NewError(category Category, code, message string, details Object) *Error {
	if details == nil {
		details = Object{}
	}
	return &Error{Category: category, Code: code, Message: message, Details: details}
}

// Wrap 构造稳定错误并保留底层原因，供 errors.Is/As 使用；原因文本不进入输出。
func Wrap(cause error, category Category, code, message string, details Object) *Error {
	e := NewError(category, code, message, details)
	e.cause = cause
	return e
}

// WithHints 给错误附加 hints 并返回同一个错误，便于在构造后链式补充恢复建议。
//
// 命令处理函数返回的错误会由 CLI 框架连同这些 hints 一起输出；hints 只描述下一步动作，
// 不改变错误分类和退出码。
func (e *Error) WithHints(hints ...Hint) *Error {
	e.Hints = append(e.Hints, hints...)
	return e
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.cause }

// 框架级错误码。业务错误码由各领域包定义，这里只放 CLI 本身会产生的。
const (
	CodeInternal           = "CLI_INTERNAL_ERROR"
	CodeCancelled          = "CLI_COMMAND_CANCELLED"
	CodeOutputFailed       = "CLI_OUTPUT_FAILED"
	CodeUnknownCommand     = "CLI_UNKNOWN_COMMAND"
	CodeUnknownOption      = "CLI_UNKNOWN_OPTION"
	CodeSubcommandRequired = "CLI_SUBCOMMAND_REQUIRED"
	CodeArgumentInvalid    = "CLI_ARGUMENT_INVALID"
	CodeFormatInvalid      = "CLI_FORMAT_INVALID"
	CodeFormatUnsupported  = "CLI_FORMAT_UNSUPPORTED"
	CodePrettyUnsupported  = "CLI_PRETTY_FORMAT_UNSUPPORTED"
	CodeShowHelp           = "CLI_SHOW_HELP"
	CodeUseNDJSON          = "CLI_USE_NDJSON"
	// CodeJSONLimitExceeded 表示 JSON 聚合输出超过 maxItems/maxBytes；换 NDJSON 是可行恢复动作。
	CodeJSONLimitExceeded = "CLI_JSON_LIMIT_EXCEEDED"
	// CodeItemLimitExceeded 表示单个 item 超过上限；换格式无法修复，因此不提供 NDJSON hint。
	CodeItemLimitExceeded = "CLI_ITEM_LIMIT_EXCEEDED"
)

// profile 错误仅公开层级、名字、路径与稳定原因，不回显配置正文。
const (
	CodeProfileNotFound    = "PROFILE_NOT_FOUND"
	CodeProfileExists      = "PROFILE_EXISTS"
	CodeProfileNameInvalid = "PROFILE_NAME_INVALID"
	CodeProfileCorrupt     = "PROFILE_FILE_INVALID"
	CodeProfileIO          = "PROFILE_IO_FAILED"
)

// MarshalValue 按协议 canonical 形状序列化一个值（关闭 HTML 转义、不缩进）。
//
// 框架用它测量 item 与 JSON 聚合 envelope 的字节数，保证“上限检查”和“真正写出的字节”是同一份
// 序列化结果；调用方不得自己再拼一次 JSON，否则两处可能对特殊字符给出不同长度。
func MarshalValue(v any) ([]byte, error) { return marshal(v, false) }

// ApplicationArgv 由已注册命令路径构造完整 `w2x` argv。
//
// 它是 executable hint 的唯一 argv 来源：第一个元素固定为 w2x，路径每段必须是非空、非选项的单段
// 标识，额外参数不允许空串或换行。这样 hint 不可能变成“另一条命令”，也不需要任何 shell 转义或
// 字符串拼接。JSON/NDJSON 输出保留结构化 argv，text 渲染由展示层负责。
func ApplicationArgv(path []string, extra ...string) ([]string, error) {
	argv := make([]string, 0, len(path)+len(extra)+1)
	argv = append(argv, "w2x")
	for _, segment := range path {
		if !argvSegmentValid(segment) || strings.HasPrefix(segment, "-") {
			return nil, fmt.Errorf("argv path segment %q is invalid", segment)
		}
		argv = append(argv, segment)
	}
	for _, value := range extra {
		if !argvSegmentValid(value) {
			return nil, fmt.Errorf("argv argument %q is invalid", value)
		}
		argv = append(argv, value)
	}
	return argv, nil
}

// ApplicationArgvOrNil 是 ApplicationArgv 的 hint 便捷形式：非法输入返回 nil。
//
// hint 的 command 是可选的，非法 argv 只表示这条 hint 不应该伪造命令；argv 仍由 ApplicationArgv
// 生成，保证 executable hint 只有一个来源。
func ApplicationArgvOrNil(path []string, extra ...string) []string {
	argv, err := ApplicationArgv(path, extra...)
	if err != nil {
		return nil
	}
	return argv
}

// HintCommandOrNil 用已注册命令路径构造可选的 hint command。
//
// 返回值在 argv 非法时为 nil，调用方把它直接赋给 Hint.Command 即可：不伪造命令，也不让 hint
// 变成字符串拼接的另一条命令。
func HintCommandOrNil(path []string, extra ...string) *HintCommand {
	argv := ApplicationArgvOrNil(path, extra...)
	if argv == nil {
		return nil
	}
	return &HintCommand{Argv: argv}
}

// argvSegmentValid 校验单个 argv 元素：非空、无控制字符与换行。
func argvSegmentValid(segment string) bool {
	if segment == "" {
		return false
	}
	for _, r := range segment {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// FromError 把任意错误转成对外稳定错误。
//
// 已经是 *Error 的原样返回；context 取消统一成 CLI_COMMAND_CANCELLED，不让取消混进 internal；
// 其他未分类错误一律是 CLI_INTERNAL_ERROR，且不回显原始文本，避免把路径、正文或凭据带到输出里。
func FromError(err error) *Error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		return pe
	}
	if errors.Is(err, context.Canceled) {
		return Wrap(err, CategoryOperational, CodeCancelled, "Command was cancelled", nil)
	}
	return Wrap(err, CategoryInternal, CodeInternal, "Internal error", nil)
}

// Warning 是非致命诊断，不改变退出码。
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details Object `json:"details,omitempty"`
}

// HintKind 区分建议的用途。
type HintKind string

const (
	HintNextStep   HintKind = "next-step"
	HintRecovery   HintKind = "recovery"
	HintDiagnostic HintKind = "diagnostic"
)

// HintCommand 只保存结构化 argv，不拼 shell 字符串，Agent 不需要也不应该经过 shell 执行它。
type HintCommand struct {
	Argv []string `json:"argv"`
}

// Hint 是给 Agent 的下一步建议。
type Hint struct {
	Code    string       `json:"code"`
	Kind    HintKind     `json:"kind"`
	Message string       `json:"message"`
	Command *HintCommand `json:"command,omitempty"`
}
