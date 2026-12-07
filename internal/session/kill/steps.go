package kill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
)

// pendingKillResources 返回全部 pending 的 killing state 资源状态。
func pendingKillResources() session.KillResources {
	return session.KillResources{
		Process:           session.KillResourcePending,
		Sidecars:          session.KillResourcePending,
		Storage:           session.KillResourcePending,
		Runtime:           session.KillResourcePending,
		Operations:        session.KillResourcePending,
		Config:            session.KillResourcePending,
		State:             session.KillResourcePending,
		WorkspaceBindings: session.KillResourcePending,
	}
}

// killResources 把 durable killing 资源状态投影成回执状态。
//
// 两边的字符串几乎相同，但 `verified-absent` 在回执里是 `absent`。手工映射而不是反射：这是公共
// 输出形状，任何新增枚举都必须在这里显式决定。
func killResources(resources session.KillResources) killstore.Resources {
	return killstore.Resources{
		Process:           receiptStatus(resources.Process),
		Sidecars:          receiptStatus(resources.Sidecars),
		Storage:           receiptStatus(resources.Storage),
		Runtime:           receiptStatus(resources.Runtime),
		Operations:        receiptStatus(resources.Operations),
		Config:            receiptStatus(resources.Config),
		State:             receiptStatus(resources.State),
		WorkspaceBindings: receiptStatus(resources.WorkspaceBindings),
	}
}

// receiptStatus 映射单个资源状态。
func receiptStatus(status session.KillResourceStatus) killstore.ResourceStatus {
	switch status {
	case session.KillResourceDeleted:
		return killstore.StatusDeleted
	case session.KillResourceVerifiedAbsent:
		return killstore.StatusAbsent
	default:
		return killstore.StatusPending
	}
}

// completedSteps 从 durable 资源状态推导已完成的批次。
//
// 它是“state 是权威”的体现：恢复路径不依赖进程内的 completed 列表，而是重新从 state 里读哪些
// 资源类别已经是终态。
func completedSteps(resources session.KillResources) []killstore.Step {
	steps := []killstore.Step{}
	if terminalStatus(resources.Process) && terminalStatus(resources.Sidecars) {
		steps = append(steps, killstore.StepProcess)
	}
	if terminalStatus(resources.Storage) {
		steps = append(steps, killstore.StepStorage)
	}
	if terminalStatus(resources.Runtime) {
		steps = append(steps, killstore.StepRuntime)
	}
	if terminalStatus(resources.Operations) {
		steps = append(steps, killstore.StepOperations)
	}
	if terminalStatus(resources.Config) {
		steps = append(steps, killstore.StepConfig)
	}
	return steps
}

// terminalStatus 判断单个资源状态是否已是终态。
func terminalStatus(status session.KillResourceStatus) bool {
	return status == session.KillResourceDeleted || status == session.KillResourceVerifiedAbsent
}

// runProcessBatch 停止（或证明不需要停止）owned 进程树。
//
// 只有准入阶段已经通过完整组合证明的 live root 才会进入 proc.Stop：它内部会再次证明 nonce、
// metadata/API PID、exact argv 与 birth token，任何一步失败都不发 signal。
func (u *UseCase) runProcessBatch(
	ctx context.Context,
	tgt target,
	resources session.KillResources,
	owned processState,
) (session.KillResources, string, []session.Residual) {
	if owned == processAbsent || !tgt.hasPlan {
		resources.Process = session.KillResourceVerifiedAbsent
		resources.Sidecars = session.KillResourceVerifiedAbsent
		return resources, "", nil
	}
	client, err := u.deps.ControlClient(tgt.plan.Port)
	if err != nil {
		// 准入阶段已经证明过 control 可用；这里失败只能说明状态在批次之间变了，按 incomplete 处理。
		return resources, "CONTROL_CLIENT_UNAVAILABLE", nil
	}
	result, stopErr := u.deps.Process.Stop(ctx, tgt.plan, client)
	residuals := provision.MapProcResiduals(result.Residuals)
	failure, reason := "", result.Reason
	switch {
	case stopErr != nil:
		failure = "STOP_COMMAND_FAILED"
		if reason == "" {
			reason = protocol.FromError(stopErr).Code
		}
	case !result.Proven:
		failure = "OWNERSHIP_UNPROVEN"
	case !result.Complete:
		failure = "STOP_INCOMPLETE"
		if reason == "" {
			reason = "stop-incomplete"
		}
	}
	if failure != "" {
		// 三种停止失败共享诊断补全；有逐项 residual 时不覆盖，否则只带稳定原因，不泄露原始错误。
		if len(residuals) == 0 && reason != "" {
			residuals = []session.Residual{{Kind: session.ResidualProcess, ReasonCode: reason}}
		}
		return resources, failure, residuals
	}
	resources.Process = session.KillResourceDeleted
	resources.Sidecars = session.KillResourceDeleted
	return resources, "", nil
}

// runStorageBatch 删除 Whistle storage 目录。
func (u *UseCase) runStorageBatch(tgt target, resources session.KillResources) (session.KillResources, string) {
	if tgt.storage == nil {
		resources.Storage = session.KillResourceVerifiedAbsent
		return resources, ""
	}
	verdict := deleteStorage(tgt.sessionID, *tgt.storage)
	switch verdict.Kind {
	case removalDeleted, removalAbsent:
		resources.Storage = verdict.resourceStatusSession()
		return resources, ""
	case removalUnsafe:
		return resources, "STORAGE_" + verdict.Reason
	default:
		return resources, "STORAGE_DELETE_FAILED"
	}
}

// resourceStatusSession 把删除结论投影成 durable 资源状态。
func (d deletion) resourceStatusSession() session.KillResourceStatus {
	switch d.Kind {
	case removalDeleted:
		return session.KillResourceDeleted
	case removalAbsent:
		return session.KillResourceVerifiedAbsent
	default:
		return session.KillResourcePending
	}
}

// runRuntimeBatch 删除 generated config / Starting metadata / error file 与观察者状态目录。
//
// 顺序固定：先删精确文件，再删 `runtime/observers/<uuid>/`。两者任一步失败都让整个批次停在 pending
// 并保留原因，不把“部分删掉”记成完成；观察者目录本来不存在时该批次仍可判为 absent。
func (u *UseCase) runRuntimeBatch(tgt target, resources session.KillResources) (session.KillResources, string) {
	status, reason := deleteRuntime(u.deps.Paths, tgt.runtimeFiles)
	if reason != "" {
		return resources, reason
	}
	observerStatus, observerReason := deleteObservers(u.deps.Paths, tgt.sessionID)
	if observerReason != "" {
		return resources, observerReason
	}
	resources.Runtime = sessionStatus(combineRuntimeStatus(status, observerStatus))
	return resources, ""
}

// combineRuntimeStatus 合并“精确 artifact”与“观察者目录”两个删除结论。
//
// 任一删除成功就是 deleted；两者都不存在才是 absent。pending 不会走到这里（失败已提前返回）。
func combineRuntimeStatus(left, right killstore.ResourceStatus) killstore.ResourceStatus {
	if left == killstore.StatusDeleted || right == killstore.StatusDeleted {
		return killstore.StatusDeleted
	}
	return killstore.StatusAbsent
}

// runOperationsBatch 删除本 Session 的 operations 记账目录。
func (u *UseCase) runOperationsBatch(tgt target, resources session.KillResources) (session.KillResources, string) {
	verdict := deleteOperations(u.deps.Paths, tgt.sessionID)
	switch verdict.Kind {
	case removalDeleted, removalAbsent:
		resources.Operations = verdict.resourceStatusSession()
		return resources, ""
	case removalUnsafe:
		return resources, "OPERATIONS_" + verdict.Reason
	default:
		return resources, "OPERATIONS_DELETE_FAILED"
	}
}

// runConfigBatch 删除 Session 自己的 Rules/Values/Record 配置子树。
//
// 只删 `sessions/<uuid>/{rules,values,records}` 三个固定 basename 的真实目录；未知内容留在原地，
// 由 state 批次拒绝删除整个目录（fail closed），而不是被顺带带走。
func (u *UseCase) runConfigBatch(tgt target, resources session.KillResources) (session.KillResources, string) {
	removal, err := store.RemoveSessionConfig(u.deps.Paths, tgt.sessionID)
	if err != nil {
		var unsafeErr *storage.UnsafeEntryError
		if errors.As(err, &unsafeErr) {
			return resources, "CONFIG_" + unsafeErr.Reason
		}
		return resources, "CONFIG_DELETE_FAILED"
	}
	if removal.Removed {
		resources.Config = session.KillResourceDeleted
	} else {
		resources.Config = session.KillResourceVerifiedAbsent
	}
	return resources, ""
}

// sessionStatus 把回执资源状态投影回 durable 状态。
//
// 两边共用 pending/deleted，但“已验证不存在”在回执里是 absent、在 state 里是 verified-absent；
// skipped 在 state 里没有对应值，按已验证不存在记录。
func sessionStatus(status killstore.ResourceStatus) session.KillResourceStatus {
	switch status {
	case killstore.StatusDeleted:
		return session.KillResourceDeleted
	case killstore.StatusAbsent, killstore.StatusSkipped:
		return session.KillResourceVerifiedAbsent
	default:
		return session.KillResourcePending
	}
}

// stateDigest 返回 state 的 canonical 摘要（claim 的 expectedStateDigest）。
//
// 摘要只用于“证明与 commit 之间 state 没有被合法 mutation 改写”，不承担密码学授权；因此对
// canonical 编码做 SHA-256 就够了。
func stateDigest(state session.State) (string, error) {
	data, err := session.EncodeState(state)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// failureAuditOf 返回该 state 已有的 failure audit。
//
// State 接口不暴露 FailureAudit（每个 variant 自己持有），因此这里用显式 type switch 而不是反射：
// 新增 variant 时编译器不会提示，测试里的 killing 往返断言会兜住。
func failureAuditOf(state session.State) []session.FailureAuditEntry {
	switch typed := state.(type) {
	case *session.CreatingState:
		return typed.FailureAudit
	case *session.StartingState:
		return typed.FailureAudit
	case *session.RunningState:
		return typed.FailureAudit
	case *session.StoppingState:
		return typed.FailureAudit
	case *session.StoppedState:
		return typed.FailureAudit
	case *session.RecoveringNewState:
		return typed.FailureAudit
	case *session.RecoveringStartState:
		return typed.FailureAudit
	case *session.RecoveringStopState:
		return typed.FailureAudit
	default:
		return []session.FailureAuditEntry{}
	}
}
