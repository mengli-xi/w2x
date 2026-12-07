// Package getdata 是 Whistle 2.10.9 /cgi-bin/get-data 的只读 HTTP 适配器。
//
// 它只负责构造已确认安全的查询、校验信封形状并把单条记录解析成“Whistle 说了什么”的事实；
// 不做 filter 求值、观察状态机、正文解码、ID 排序或缓存存活推断，也不判断单个字段能否用于
// 过滤。所有查询都必须显式给出游标或使用 startTime=-1 的无正文形式，避免误把“最近请求”当成
// 发现结果。
//
// 检查点 4 起它还负责三件“观察层需要、但只有适配器能确认”的事实：发现请求可同请求核对锚点
// 存在性（Response.Anchor）、status 刷新响应被标成部分记录（Response.StatusRefresh + Body.State）、
// 以及每轮响应里的源实例身份（Response.Server）。缓存是否连续、目标是否交付等判断仍属观察层。
//
// 校验分两层：
//   - 信封（ec/data/newIds/ids/data/lastId/endId/hasNew/composerTime）严格：字段缺失、
//     null、类型不符都返回稳定错误，因为调用方必须能相信“这一页有哪些记录”。信封里的
//     server 身份是例外：它不影响记录集合，宽松解析并允许缺失。
//   - 单条记录宽松：字段缺失、null、类型不符、res.statusCode 的 "aborted"/
//     "captureError" 都原样保留为 Field 事实，由 `internal/traffic/whistlesource` 映射后
//     交给规范化层判定并记 metadata issue。只有“记录不是对象”和“没有与 key 一致的 id”
//     仍让整页失败：那是记录表的身份，没有单条错误通道能表达。
//
// 例外仍是信封事实：null 的 endId/lastId/hasNew/composerTime 与缺失含义不同，
// 2.10.9 正常输出不会出现 null，因此按非法形状处理，不能降级成空结果。
package getdata

import (
	"fmt"
	"strings"
)

// Reason 是适配器错误的闭合原因集合。对外只暴露 reason 与固定字段路径，
// 不携带 URL、请求 ID、正文或上游原始文本，避免状态与流量内容进入错误输出。
type Reason string

const (
	// ReasonConfigurationInvalid 表示控制地址或客户端配置不合法。
	ReasonConfigurationInvalid Reason = "configuration-invalid"
	// ReasonRequestInvalid 表示调用方请求参数不合法，未发出 HTTP 请求。
	ReasonRequestInvalid Reason = "request-invalid"
	// ReasonRequestFailed 表示连接失败或响应读取在非超时/非取消情况下中断。
	ReasonRequestFailed Reason = "request-failed"
	// ReasonSourceUnreachable 表示与 Whistle 控制端口建立连接失败（典型是 Session 被
	// stop/kill 后端口不再监听，契约 §15.9）。
	//
	// 与 request-failed/timeout/response-invalid 分开：观察层据此按“源故障”结束本次观察，
	// 而不是把“连不上”当成“没有新请求”或数据形状问题。
	ReasonSourceUnreachable Reason = "source-unreachable"
	// ReasonRequestTimeout 表示首字节、chunk 空闲或总时限超时。
	ReasonRequestTimeout Reason = "request-timeout"
	// ReasonHTTPError 表示 Whistle 返回非 2xx 状态。
	ReasonHTTPError Reason = "http-error"
	// ReasonResponseInvalid 表示响应 JSON 形状不符合 2.10.9 的事实契约。
	ReasonResponseInvalid Reason = "response-invalid"
	// ReasonResponseTooLarge 表示响应体超过配置的字节上限。
	ReasonResponseTooLarge Reason = "response-too-large"
	// ReasonCancelled 表示调用方 context 被取消。
	ReasonCancelled Reason = "cancelled"
)

// Code 返回稳定的机器可读错误码，形如 WHISTLE_GET_DATA_RESPONSE_INVALID。
func (r Reason) Code() string {
	return "WHISTLE_GET_DATA_" + strings.ToUpper(strings.ReplaceAll(string(r), "-", "_"))
}

// Error 是适配器唯一的错误类型。
//
// 字段都是闭合值：reason 决定错误码，path 是固定字段路径（例如 $.data.newIds），
// HTTPStatus 只用于进程内诊断，不进入 Details。cause 仅支持 errors.Is/As，不参与文本。
type Error struct {
	reason     Reason
	path       string
	httpStatus int
	cause      error
}

// Error 只拼稳定错误码和字段路径，不回显任何请求内容。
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

// newError 构造不带底层原因的错误。
func newError(reason Reason, path string) *Error {
	return &Error{reason: reason, path: path}
}

// newErrorWithCause 构造保留底层原因的错误；cause 文本不会出现在 Error() 中。
func newErrorWithCause(cause error, reason Reason, path string) *Error {
	return &Error{reason: reason, path: path, cause: cause}
}

// responseInvalid 是响应形状校验的统一入口，保证 path 使用固定写法。
func responseInvalid(path string) *Error {
	return newError(ReasonResponseInvalid, path)
}
