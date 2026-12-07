package wait

import (
	"context"
	"errors"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/getdata"
)

// sessionChangedError 的 details.reason 闭合集合。
//
// 三种证据都指向同一件事（观察中的运行实例已经不是准备时那一个），但保留触发原因能让 Agent 与
// 排障者判断是外部重启、同端口换实例还是身份 nonce 变了。
const (
	// ReasonStateIncarnation 表示 durable state 的 incarnation 变了。
	ReasonStateIncarnation = "state-incarnation"
	// ReasonServerPID 表示 get-data 信封里的 server.pid 与准备时固定的不一致（契约 §15.9）。
	ReasonServerPID = "server-pid"
	// ReasonIdentityNonce 表示控制端口上的身份 nonce 与 durable state 不符。
	ReasonIdentityNonce = "identity-nonce"
)

// sessionNotRunningError 构造“观察期间 Session 已不在 running”的错误。
//
// 与 rules/values/record/traffic 共用 `SESSION_NOT_RUNNING`：Agent 只需要一个“先 start”的信号。
func sessionNotRunningError(sessionID string, lifecycle session.Status) error {
	return protocol.NewError(protocol.CategoryOperational, session.CodeNotRunning,
		"Traffic observation requires a running Session",
		protocol.Object{"sessionId": sessionID, "lifecycle": string(lifecycle)})
}

// sessionChangedError 构造“观察期间运行实例换代”的错误。
//
// details 只给 sessionId、准备时固定的 sourceEpoch 与闭合的触发原因：新的 incarnation/pid 不复述，
// 避免把内部运行身份带进输出；Agent 需要的是“重新 wait 一次”。
func sessionChangedError(sessionID, epoch, reason string) error {
	return protocol.NewError(protocol.CategoryOperational, source.CodeSessionChanged,
		"Session was restarted while traffic was being observed",
		protocol.Object{"sessionId": sessionID, "sourceEpoch": epoch, "reason": reason})
}

// stateIOError 构造“观察期间读不到 state 文件”的错误。
//
// 与 session 包共用 `SESSION_STATE_IO_FAILED`：这是文件系统层面的失败，不是“Session 不存在”，不能
// 混成 SESSION_NOT_FOUND 让 Agent 以为已经被删除。
func stateIOError(err error) error {
	return protocol.Wrap(err, protocol.CategoryOperational, session.CodeStateIOFailed,
		"Session state could not be read while observing", nil)
}

// prepareTimeoutError 构造准备预算超时的错误。
//
// 复用 get-data 适配器的 request-timeout 码：准备阶段唯一的外部动作就是读 Whistle 缓存尾（准入的
// 健康探测有自己的更小预算），预算超了就是“这次读取没在预算内完成”，不新造机器可读码。
func prepareTimeoutError(budget int64) error {
	return protocol.NewError(protocol.CategoryOperational, getdata.ReasonRequestTimeout.Code(),
		"Traffic observation could not establish its starting point in time",
		protocol.Object{
			"reason":   string(getdata.ReasonRequestTimeout),
			"path":     "$",
			"budgetMs": budget,
		})
}

// serverIdentityMissingError 构造“响应没有可用的源实例身份”的错误。
//
// 契约 §15.7：每轮 get-data 都带 server 对象。缺 PID 时观察层不能声称“仍是同一个实例”，也不能把
// 它当成某一轮没有新请求——只能按源响应不可信结束。
func serverIdentityMissingError() error {
	return protocol.NewError(protocol.CategoryOperational, getdata.ReasonResponseInvalid.Code(),
		"Whistle get-data response does not identify the running instance",
		protocol.Object{"reason": string(getdata.ReasonResponseInvalid), "path": "$.server.pid"})
}

// internalError 构造稳定的内部错误（装配/编程问题，不带原始文本）。
func internalError(message string, cause error) error {
	return protocol.Wrap(cause, protocol.CategoryInternal, protocol.CodeInternal, message, nil)
}

// readFailure 是一轮读取失败的分类结果。
//
// err 是对外稳定错误（已按 get-data/取消/状态机语义折算）；transport 表示这属于“这一轮没读到”，
// 可以在有界窗口内重试；cancelled 表示调用方取消，必须立刻结束观察。
type readFailure struct {
	err       error
	transport bool
	cancelled bool
}

// failureOf 包装一个稳定错误。
func failureOf(err error) *readFailure { return &readFailure{err: err} }

// cancelledFailure 包装调用方取消。
//
// 统一走 `source.GetDataFailure` 的映射，保证取消的机器可读码是框架的 CLI_COMMAND_CANCELLED，
// 而不是被当成普通操作失败（退出码会从 1 变成另一个类别）。
func cancelledFailure(err error) *readFailure {
	return &readFailure{err: source.GetDataFailure(err), cancelled: true}
}

// transportFailure 包装一个可重试的传输失败。
func transportFailure(err error) *readFailure {
	return &readFailure{err: err, transport: true}
}

// classifyGetDataFailure 把适配器错误折算成稳定错误并分类。
func classifyGetDataFailure(err error) *readFailure {
	mapped := source.GetDataFailure(err)
	var failure *getdata.Error
	if !errors.As(err, &failure) {
		// 端口实现可能直接返回 ctx 错误；取消优先，其余按稳定失败处理。
		if errors.Is(err, context.Canceled) {
			return cancelledFailure(err)
		}
		return failureOf(mapped)
	}
	switch {
	case failure.Reason() == getdata.ReasonCancelled:
		return cancelledFailure(err)
	case isRetryableTransport(failure.Reason()):
		return transportFailure(mapped)
	default:
		return failureOf(mapped)
	}
}
