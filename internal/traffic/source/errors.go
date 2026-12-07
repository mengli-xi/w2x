package source

import (
	"context"
	"errors"
	"unicode/utf8"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/whistle/getdata"
)

// 源层的稳定错误码。
//
// 只补充 traffic 读取自己的事实；Session 生命周期、目标解析、健康探测与 get-data 适配器的错误
// 沿用它们自己的 code（ADR 0018 R27：不为同一个事实造第二套机器可读码）。
const (
	// CodeSessionNotRunning 表示目标 Session 不是 running（与 rules/values/record 同码）。
	CodeSessionNotRunning = "SESSION_NOT_RUNNING"
	// CodeSessionChanged 表示读取期间源运行实例（incarnation）变了，结果不能混代。
	CodeSessionChanged = "SESSION_CHANGED"
	// CodeTrafficNotFound 表示给定 traffic-id 不在当前保留缓存里（取代旧的 LIVE_TRAFFIC_NOT_FOUND）。
	CodeTrafficNotFound = "TRAFFIC_NOT_FOUND"
	// CodeSourceIncomplete 表示记录存在，但没有足够事实构成一个可用的 capture。
	CodeSourceIncomplete = "TRAFFIC_SOURCE_INCOMPLETE"
)

// MaxTrafficIDBytes 是 traffic-id 的字节上限。
//
// 与 `internal/whistle/getdata` 的 ID 形状规则一致（128 B）：超过它一定是拼错了参数，不能把
// 一个超长值发到上游再靠 400 报错。
const MaxTrafficIDBytes = 128

// sessionNotRunningError 构造“只允许 running Session”的错误。
func sessionNotRunningError(sessionID string, lifecycle session.Status) error {
	return protocol.NewError(protocol.CategoryOperational, CodeSessionNotRunning,
		"Traffic queries require a running Session",
		protocol.Object{"sessionId": sessionID, "lifecycle": string(lifecycle)})
}

// sessionChangedError 构造“读取期间源换代”的错误。
//
// details 只给 sessionId 与本次使用的 sourceEpoch：新 incarnation 不复述，避免把内部运行身份
// 带进输出；Agent 需要的是“重试一次”，不是另一份令牌。
func sessionChangedError(sessionID, epoch string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeSessionChanged,
		"Session was restarted while traffic was being read",
		protocol.Object{"sessionId": sessionID, "sourceEpoch": epoch})
}

// trafficNotFoundError 构造“该 ID 不在保留缓存里”的错误。
//
// 不区分“从未存在”与“已被清理”：Whistle 只有当前保留缓存，没有淘汰账本，声称其中之一就是
// 伪造证据（ADR 0018 R27）。
func trafficNotFoundError(trafficID string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeTrafficNotFound,
		"Traffic record was not found in the Whistle cache",
		protocol.Object{"trafficId": trafficID})
}

// trafficIDInvalidError 构造 traffic-id usage 错误。
func trafficIDInvalidError(reason string) error {
	return protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid,
		"Traffic ID must be a bounded opaque token",
		protocol.Object{"argument": "traffic-id", "reason": reason, "maximumBytes": MaxTrafficIDBytes})
}

// sourceIncompleteError 构造“记录无法规范化”的错误。
//
// path 是规范化层的固定字段路径（例如 `$.startTime`），不含记录原文。
func sourceIncompleteError(trafficID, path string, cause error) error {
	return protocol.Wrap(cause, protocol.CategoryOperational, CodeSourceIncomplete,
		"Traffic record does not carry enough facts to be used",
		protocol.Object{"trafficId": trafficID, "reason": "record-unusable", "path": path})
}

// ValidateTrafficID 校验 traffic-id 的形状，返回可直接用于 `ids=` 的值。
//
// 规则与 `getdata.NewRefreshRequest` 的 ID 校验一致：非空、不超过 128 B、不以 `-` 开头（-1/-2 是
// Whistle 的 startTime 特殊语义）、不含逗号（上游 ids 参数的分隔符）、不含控制字符且是合法 UTF-8。
// 命令层必须在准入之前调用它：usage 错误不能等到探测过 Whistle 才报。
func ValidateTrafficID(raw string) (string, error) {
	switch {
	case raw == "":
		return "", trafficIDInvalidError("empty")
	case len(raw) > MaxTrafficIDBytes:
		return "", trafficIDInvalidError("size-limit")
	case raw[0] == '-':
		return "", trafficIDInvalidError("leading-dash")
	}
	for _, r := range raw {
		if r == ',' {
			return "", trafficIDInvalidError("comma")
		}
		if r < 0x20 || r == 0x7f {
			return "", trafficIDInvalidError("control-character")
		}
	}
	if !utf8.ValidString(raw) {
		return "", trafficIDInvalidError("invalid-utf8")
	}
	return raw, nil
}

// GetDataFailure 把适配器的失败折算成可输出的稳定错误。
//
// 适配器只暴露 reason 与固定字段路径，这里原样保留它的 code（让 Agent 能区分超时、源不可达、
// 形状非法与响应过大）；只有“调用方取消”映射到框架统一的 CLI_COMMAND_CANCELLED，否则取消会被
// 当成普通操作失败，退出码也会从 1 变成另一个类别。
//
// 观察入口（`internal/traffic/wait`）复用同一份折算：同一类 get-data 失败不能在不同命令里得到
// 两个机器可读码。
func GetDataFailure(err error) error {
	// 取消先判：适配器客户端不一定是唯一出错来源（端口实现可能直接返回 context 错误），而取消的
	// 类别必须是框架统一的 CLI_COMMAND_CANCELLED。
	if errors.Is(err, context.Canceled) {
		return protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeCancelled,
			"Traffic query was cancelled", nil)
	}
	var failure *getdata.Error
	if !errors.As(err, &failure) {
		return protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeInternal,
			"Whistle get-data query failed", nil)
	}
	details := protocol.Object{"reason": string(failure.Reason()), "path": failure.Path()}
	if failure.HTTPStatus() != 0 {
		details["httpStatus"] = failure.HTTPStatus()
	}
	if failure.Reason() == getdata.ReasonCancelled {
		return protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeCancelled,
			"Traffic query was cancelled", details)
	}
	return protocol.Wrap(err, protocol.CategoryOperational, failure.Code(),
		"Whistle get-data query failed", details)
}

// internalError 构造稳定的内部错误。
func internalError(message string) error {
	return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, message, nil)
}
