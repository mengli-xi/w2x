package observe

import "w2x/internal/protocol"

// 观察状态机的稳定错误码（COMMANDS §5）。
//
// 全部是 operational（exit 1）：它们表示“这次观察无法继续”，不是用法错误，也不代表 Session
// 本身坏了。取消、Session 换代、get-data 失败由调用方用它们自己的稳定码上浮（R29）。
const (
	// CodeBoundaryLost 表示需要继续发现目标时，无法证明原观察边界仍然安全（R31）。
	CodeBoundaryLost = "OBSERVATION_BOUNDARY_LOST"
	// CodeCapacityExceeded 表示有界候选/目标/诊断状态不足，不能静默丢候选。
	CodeCapacityExceeded = "OBSERVATION_CAPACITY_EXCEEDED"
	// CodeCandidateLost 表示已读且仍可能匹配的候选未取终态就从缓存消失。
	CodeCandidateLost = "TRAFFIC_CANDIDATE_LOST"
	// CodeTargetLost 表示锁定目标的最终结果尚未取得就不可读。
	CodeTargetLost = "TRAFFIC_TARGET_LOST"
)

// boundaryLostError 构造观察边界失效的错误。
//
// details 只给闭合原因与本次运行冻结的 reqCacheSize：Agent 需要知道“重新 wait 一次”，不需要
// 内部游标或身份信息。
func boundaryLostError(reason string, reqCacheSize int) error {
	return protocol.NewError(protocol.CategoryOperational, CodeBoundaryLost,
		"Traffic observation boundary is no longer safe; the wait must restart",
		protocol.Object{"reason": reason, "reqCacheSize": reqCacheSize})
}

// capacityError 构造观察容量不足的错误。
func capacityError(maximum int) error {
	return protocol.NewError(protocol.CategoryOperational, CodeCapacityExceeded,
		"Traffic observation could not track more candidate traffic without dropping evidence",
		protocol.Object{"maximumTrackedIds": maximum})
}

// candidateLostError 构造候选丢失的错误。
//
// 它说明“判断所需的事实丢了”，不声称这条请求必然匹配或业务失败。
func candidateLostError(trafficID string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeCandidateLost,
		"Traffic candidate was evicted before its terminal state could be read",
		protocol.Object{"trafficId": trafficID})
}

// targetLostError 构造目标丢失的错误。
func targetLostError(trafficID string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeTargetLost,
		"Matched traffic was evicted before its final result could be read",
		protocol.Object{"trafficId": trafficID})
}
