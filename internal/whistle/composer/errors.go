// Package composer 是 Whistle 2.10.9 /cgi-bin/composer 的重放适配器。
//
// 职责边界：本包只把一次已经通过完整性校验的重放请求编码成 composer JSON、有界读取回包并把
// 六种已知回包形状（wait 完整回包、no-wait ack、2 MiB 提前回包、Whistle 渲染的 502 页面、
// `headers:""` + 错误栈、CONNECT 精简回包）解析成规范化响应事实。它不读取 traffic 记录、不判断
// Session 准入、不决定输出投影，也不重试：POST 之后任何无法证明结果的失败都由调用方映射成
// effect-unknown。
//
// 控制地址只允许 loopback IPv4；回包字节先按 wire/decoded 两级上限读取，再按 traffic capture 的
// 3 MiB 正文上限与 header 条目上限裁剪，超限一律返回 adapter-limit-exceeded 原因，而不是把被
// 截断的回包当成完整结果。
package composer

import (
	"fmt"
	"strings"
)

// Reason 是适配器错误的闭合原因集合。
//
// 对外只暴露 reason 与固定字段路径，不携带 URL、请求 ID、正文或上游原始文本。
type Reason string

const (
	// ReasonConfigurationInvalid 表示控制地址或客户端配置不合法。
	ReasonConfigurationInvalid Reason = "configuration-invalid"
	// ReasonRequestInvalid 表示调用方请求参数不合法，未发出 HTTP 请求。
	ReasonRequestInvalid Reason = "request-invalid"
	// ReasonRequestFailed 表示连接失败或响应读取在非超时/非取消情况下中断。
	ReasonRequestFailed Reason = "request-failed"
	// ReasonRequestTimeout 表示 composer 单次请求的总时限用尽。
	ReasonRequestTimeout Reason = "timeout"
	// ReasonHTTPError 表示 Whistle 返回非 2xx 状态。
	ReasonHTTPError Reason = "http-error"
	// ReasonRejected 表示回包 ec 非 0，Whistle 明确拒绝了重放请求。
	ReasonRejected Reason = "rejected"
	// ReasonResponseInvalid 表示回包 JSON 形状不符合 2.10.9 的 Composer 契约。
	ReasonResponseInvalid Reason = "response-invalid"
	// ReasonAdapterLimitExceeded 表示回包超过 wire/decoded 字节上限。
	ReasonAdapterLimitExceeded Reason = "adapter-limit-exceeded"
	// ReasonCancelled 表示调用方 context 在 POST 之后被取消。
	ReasonCancelled Reason = "cancelled"
)

// Code 返回稳定的机器可读错误码，形如 WHISTLE_COMPOSER_RESPONSE_INVALID。
func (r Reason) Code() string {
	return "WHISTLE_COMPOSER_" + strings.ToUpper(strings.ReplaceAll(string(r), "-", "_"))
}

// Error 是适配器唯一的错误类型。
//
// 字段都是闭合值：reason 决定错误码，path 是固定字段路径（例如 $.res.statusCode），HTTPStatus
// 只用于进程内诊断，不进入 Details。cause 仅支持 errors.Is/As，不参与文本。
type Error struct {
	reason     Reason
	path       string
	httpStatus int
	cause      error
}

// Error 只拼稳定错误码和字段路径，不回显任何请求或响应内容。
func (e *Error) Error() string {
	if e.path == "" {
		return e.reason.Code()
	}
	return fmt.Sprintf("%s (%s)", e.reason.Code(), e.path)
}

// Unwrap 暴露底层原因，供调用方区分 context 取消等进程内语义。
func (e *Error) Unwrap() error { return e.cause }

// Reason 返回闭合的失败原因。
func (e *Error) Reason() Reason { return e.reason }

// Code 返回稳定错误码。
func (e *Error) Code() string { return e.reason.Code() }

// Path 返回固定字段路径。
func (e *Error) Path() string { return e.path }

// HTTPStatus 返回触发 http-error 的状态码；其他原因返回 0。
func (e *Error) HTTPStatus() int { return e.httpStatus }

// Details 是允许进入对外输出的全部上下文：只含 reason 与 path。
func (e *Error) Details() map[string]string {
	return map[string]string{"reason": string(e.reason), "path": e.path}
}

// NewError 构造一个适配器错误，供跨包测试端口返回同一套闭合原因。
func NewError(reason Reason, path string) *Error {
	return &Error{reason: reason, path: path}
}

// newErrorWithCause 构造保留底层原因的错误；cause 文本不会出现在 Error() 中。
func newErrorWithCause(cause error, reason Reason, path string) *Error {
	return &Error{reason: reason, path: path, cause: cause}
}

// responseInvalid 是响应形状校验的统一入口。
func responseInvalid(path string) *Error {
	return NewError(ReasonResponseInvalid, path)
}
