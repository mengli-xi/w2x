package lock

import (
	"context"
	"errors"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// 稳定错误码；分类固定为 operational（exit 1）。
const (
	// CodeLocked 表示资源正被其他 mutation 持有，或 owner 不完整但仍在宽限期内。
	//
	// 命令路径上的 Acquire 会先在有界预算内排队等待（闸门 + canonical 重试），只有预算用尽才返回
	// 这个错误；details.waitedMs 给出实际等待时长，reasonCode 说明是闸门还是 canonical 侧的 busy。
	CodeLocked = "SESSION_LOCKED"
	// CodeLockLost 表示锁所有权在 effect 边界上已经消失（目录被替换或 owner 被改写）。
	CodeLockLost = "SESSION_LOCK_LOST"
	// CodeProcessIdentityUnavailable 表示无法采集自身 birth token，因此不允许发布 owner。
	CodeProcessIdentityUnavailable = "SESSION_PROCESS_IDENTITY_UNAVAILABLE"
	// CodeArtifactLimit 表示锁回收中间态超出有界集合或出现无法识别的 artifact。
	CodeArtifactLimit = "SESSION_LOCK_ARTIFACT_LIMIT"
	// CodeReleaseFailed 表示一组已获取的锁无法全部回滚释放。
	CodeReleaseFailed = "SESSION_LOCK_RELEASE_FAILED"
	// CodeStateIOFailed 表示锁相关的文件系统操作失败，reasonCode 给出具体原因。
	CodeStateIOFailed = "SESSION_STATE_IO_FAILED"
)

// resourceDetails 只把已校验的动态段放进错误 details，避免回显非法输入。
func resourceDetails(resource storage.LockResource) protocol.Object {
	details := protocol.Object{"resourceKind": string(resource.Kind)}
	if resource.Validate() != nil {
		return details
	}
	switch resource.Kind {
	case storage.LockResourceSession:
		details["sessionId"] = resource.SessionID
	case storage.LockResourceSessionName:
		details["name"] = resource.Name
	}
	return details
}

// lockedError 构造“资源被占用/中间态未过期”的稳定错误。
func lockedError(resource storage.LockResource, operation Operation, reasonCode string) *protocol.Error {
	details := resourceDetails(resource)
	details["operation"] = string(operation)
	details["reasonCode"] = reasonCode
	return protocol.NewError(protocol.CategoryOperational, CodeLocked,
		"Session resource is locked by another mutation", details)
}

// waitedLockError 构造“等待预算用尽仍未拿到排队闸门”的稳定错误。
//
// 它与锁本身无关：闸门被占说明同一资源已经有进程在排队，调用方等满了自己的预算。reasonCode 与
// waitedMs 让 Agent 能区分“一直有别的进程在改同一个 Session”和“旧版本进程占着锁不走”。
func waitedLockError(
	resource storage.LockResource,
	operation Operation,
	reasonCode string,
	waited time.Duration,
) *protocol.Error {
	classified := lockedError(resource, operation, reasonCode)
	classified.Details["waitedMs"] = waited.Milliseconds()
	return classified
}

// withWaited 给 SESSION_LOCKED 补充已经等待的时长。
//
// 只在真正启用了等待时才加这个字段：不等待的调用（测试与内部路径）报错语义与之前完全一致。
func withWaited(err error, started time.Time, wait bool) error {
	if !wait {
		return err
	}
	classified := protocol.FromError(err)
	if classified == nil || classified.Code != CodeLocked {
		return err
	}
	classified.Details["waitedMs"] = time.Since(started).Milliseconds()
	return err
}

// cancelledWaitError 构造“等待锁时命令被取消”的稳定错误。
//
// 取消优先于 busy：SIGINT/SIGTERM 之后继续报 SESSION_LOCKED 会让 Agent 误以为竞争才是原因。
func cancelledWaitError(
	resource storage.LockResource,
	operation Operation,
	cause error,
	waited time.Duration,
) *protocol.Error {
	details := resourceDetails(resource)
	details["operation"] = string(operation)
	details["reasonCode"] = "WAIT_CANCELLED"
	details["waitedMs"] = waited.Milliseconds()
	return protocol.Wrap(cause, protocol.CategoryOperational, protocol.CodeCancelled,
		"Lock wait was cancelled", details)
}

// gateFailure 把闸门获取失败折算成稳定错误。
func (l *Locker) gateFailure(
	resource storage.LockResource,
	operation Operation,
	err error,
	started time.Time,
) error {
	switch {
	case errors.Is(err, errGateBusy):
		return waitedLockError(resource, operation, "QUEUE_GATE_BUSY", time.Since(started))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return cancelledWaitError(resource, operation, err, time.Since(started))
	default:
		// 闸门文件本身的 IO 失败（EACCES、符号链接、ENOTDIR）不能降级成“无闸门继续跑”：
		// 那会让本进程在可能已有失败状态下直接进入竞争。
		return stateIOError(resource, operation, storage.ReasonOf(err))
	}
}

// lockLostError 构造“锁证据不再匹配本 handle”的稳定错误。
//
// reasonCode 固定为 OWNER_MISMATCH：目录/owner/operationId 与 handle 冻结的证明不一致。需要区分
// “quarantine 还原失败”时用 quarantineRestoreFailedError，调用方不能把两者折叠成同一原因。
func lockLostError(resource storage.LockResource, operation Operation) *protocol.Error {
	details := resourceDetails(resource)
	details["operation"] = string(operation)
	details["reasonCode"] = "OWNER_MISMATCH"
	return protocol.NewError(protocol.CategoryOperational, CodeLockLost,
		"Session mutation lock ownership was lost", details)
}

// quarantineRestoreFailedError 构造“quarantine 回读不匹配且无法还原 canonical”的稳定错误。
//
// 此时随机 quarantine 目录被保留作为 fence（避免继续发布或删除），quarantine 字段给出它的 basename
// 便于调用方诊断与人工清理；不包含 canonical 绝对路径之外的敏感信息。
func quarantineRestoreFailedError(resource storage.LockResource, operation Operation, quarantineName string) *protocol.Error {
	details := resourceDetails(resource)
	details["operation"] = string(operation)
	details["reasonCode"] = "QUARANTINE_RESTORE_FAILED"
	details["quarantine"] = quarantineName
	return protocol.NewError(protocol.CategoryOperational, CodeLockLost,
		"Session mutation lock could not be restored after quarantine", details)
}

// identityUnavailableError 构造“无法证明自身进程身份”的稳定错误。
func identityUnavailableError(resource storage.LockResource, operation Operation, reasonCode string) *protocol.Error {
	details := resourceDetails(resource)
	details["operation"] = string(operation)
	details["reasonCode"] = reasonCode
	return protocol.NewError(protocol.CategoryOperational, CodeProcessIdentityUnavailable,
		"Process birth identity is unavailable for lock ownership", details)
}

// artifactLimitError 构造“锁中间态超出有界集合”的稳定错误。
func artifactLimitError(resource storage.LockResource) *protocol.Error {
	details := resourceDetails(resource)
	details["limit"] = maxArtifactEntries
	return protocol.NewError(protocol.CategoryOperational, CodeArtifactLimit,
		"Session lock artifact limit exceeded", details)
}

// stateIOError 构造“锁文件系统操作失败”的稳定错误。
func stateIOError(resource storage.LockResource, operation Operation, reasonCode string) *protocol.Error {
	details := resourceDetails(resource)
	details["operation"] = string(operation)
	details["reasonCode"] = reasonCode
	return protocol.NewError(protocol.CategoryOperational, CodeStateIOFailed,
		"Session lock operation failed", details)
}

// releaseFailedError 构造“回滚释放失败”的稳定错误，并带上原始获取错误码。
func releaseFailedError(failed []protocol.Object, acquireErr error) *protocol.Error {
	details := protocol.Object{"locks": failed}
	if acquired := protocol.FromError(acquireErr); acquired != nil {
		details["acquireErrorCode"] = acquired.Code
	}
	return protocol.NewError(protocol.CategoryOperational, CodeReleaseFailed,
		"Session lock release could not be verified", details)
}
