package kill

import (
	"context"
	"errors"
	"path/filepath"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/killstore"
	"w2x/internal/session/provision"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// target 是本次 kill 的删除计划（只在内存里，随 commit 投影成 durable 证据）。
//
// 它不保存 nonce 之外的新事实：所有路径都由 state 身份重新推导并逐项校验，任何与持久化证据不一致
// 的推导都 fail closed。
type target struct {
	// sessionID 是不可变 UUID。
	sessionID string
	// name 是 kill 时的 current name。
	name string
	// previousLifecycle 是 kill 前的 lifecycle。
	previousLifecycle session.Status
	// kind 是回执目标种类。
	kind killstore.TargetKind
	// unallocated 表示目标从未发布 storage/port（creating reserved）。
	unallocated bool
	// candidate 是 candidate 目标的 durable 证据。
	candidate *session.CandidateAttempt
	// storage 是 allocated 目标的 storage 快照。
	storage *session.ManagedStorage
	// run 是 allocated 目标的运行身份。
	run *session.CurrentRun
	// stoppedResources 是 allocated 目标的 stopped 路径模板。
	stoppedResources *session.StoppedResources
	// plan 是停止/删除使用的精确计划；unallocated/stopped 时为零值。
	plan plan.Plan
	// hasPlan 表示 plan 可用。
	hasPlan bool
	// runtimeFiles 是本 incarnation 的精确 runtime artifact 路径。
	runtimeFiles []string
}

// processState 是准入证明对 owned root 的结论。
type processState int

const (
	// processAbsent 表示没有可 signal 的 owned root（从未启动，或已证明消失）。
	processAbsent processState = iota
	// processLive 表示存在仍存活的 owned root，必须在 process 批次里安全停止。
	processLive
)

// buildTarget 把 durable state 投影成本次 kill 的删除计划。
//
// 每个 lifecycle 只用自己该有的证据：没有 candidate 的 creating state 不伪造 storage；stopped 不
// 伪造 live run；killing 由 resumeTarget 处理。所有派生路径都由 state 身份重新计算，不直接信任
// 持久化的路径字符串。
func (u *UseCase) buildTarget(state session.State) (target, error) {
	meta := state.Identity()
	tgt := target{
		sessionID:         meta.ID,
		name:              meta.Name,
		previousLifecycle: state.Lifecycle(),
	}
	switch typed := state.(type) {
	case *session.CreatingState:
		if typed.Candidate == nil {
			tgt.kind = killstore.TargetUnallocated
			tgt.unallocated = true
			return tgt, nil
		}
		return u.candidateTarget(tgt, meta.LaunchIntent, typed.Candidate)
	case *session.StartingState:
		return u.candidateTarget(tgt, meta.LaunchIntent, &typed.Candidate)
	case *session.RecoveringNewState:
		if typed.Candidate == nil {
			tgt.kind = killstore.TargetUnallocated
			tgt.unallocated = true
			return tgt, nil
		}
		return u.candidateTarget(tgt, meta.LaunchIntent, typed.Candidate)
	case *session.RecoveringStartState:
		return u.candidateTarget(tgt, meta.LaunchIntent, &typed.Candidate)
	case *session.RunningState:
		return u.runTarget(tgt, meta.LaunchIntent, typed.Storage, &typed.CurrentRun)
	case *session.StoppingState:
		return u.runTarget(tgt, meta.LaunchIntent, typed.Storage, &typed.Operation.TargetRun)
	case *session.RecoveringStopState:
		return u.runTarget(tgt, meta.LaunchIntent, typed.Storage, &typed.Operation.TargetRun)
	case *session.StoppedState:
		storageValue := typed.Storage
		resources := typed.Resources
		tgt.kind = killstore.TargetAllocated
		tgt.storage = &storageValue
		tgt.stoppedResources = &resources
		tgt.runtimeFiles = runtimeArtifacts(u.deps.Paths, resources.CandidateID,
			[]string{resources.MetadataFile, resources.ErrorFile})
		return tgt, nil
	case *session.KillingState:
		return target{}, operational(protocol.CodeInternal,
			"Killing states must be resumed through their own checkpoint machine", nil)
	default:
		return target{}, operational(protocol.CodeInternal, "Session lifecycle cannot be killed", nil)
	}
}

// candidateTarget 用 candidate 证据构造删除计划。
func (u *UseCase) candidateTarget(tgt target, intent session.LaunchIntent, candidate *session.CandidateAttempt) (target, error) {
	built, err := u.prov.RebuildPlan(tgt.sessionID, intent, candidate.Plan)
	if err != nil {
		return target{}, err
	}
	storageValue := session.ManagedStorageFromPlan(candidate.Plan)
	tgt.kind = killstore.TargetCandidate
	tgt.candidate = candidate
	tgt.storage = &storageValue
	tgt.plan = built
	tgt.hasPlan = true
	tgt.runtimeFiles = runtimeArtifacts(u.deps.Paths, built.CandidateID,
		[]string{built.MetadataFile, built.ErrorFile})
	return tgt, nil
}

// runTarget 用已发布的运行身份构造删除计划。
func (u *UseCase) runTarget(
	tgt target,
	intent session.LaunchIntent,
	storageValue session.ManagedStorage,
	run *session.CurrentRun,
) (target, error) {
	built, err := u.prov.PlanFromRun(tgt.sessionID, intent, *run)
	if err != nil {
		return target{}, err
	}
	tgt.kind = killstore.TargetAllocated
	tgt.storage = &storageValue
	tgt.run = run
	tgt.plan = built
	tgt.hasPlan = true
	tgt.runtimeFiles = runtimeArtifacts(u.deps.Paths, run.CandidateID,
		[]string{run.MetadataFile, run.ErrorFile})
	return tgt, nil
}

// resumeTarget 从 killing state 的 durable 证据重建删除计划。
//
// commit 之后的恢复不使用任何“当前猜测”：candidate/run/stoppedResources 都来自 killing state 自己
// 冻结的目标，重建计划的派生路径必须与持久化证据逐字段一致，否则 fail closed。
func (u *UseCase) resumeTarget(killing *session.KillingState) (target, error) {
	meta := killing.Identity()
	tgt := target{
		sessionID:         meta.ID,
		name:              meta.Name,
		previousLifecycle: session.StatusKilling,
	}
	recorded := killing.Operation.Target
	switch recorded.Kind {
	case session.KillTargetUnallocated:
		tgt.kind = killstore.TargetUnallocated
		tgt.unallocated = true
		return tgt, nil
	case session.KillTargetCandidate:
		if recorded.Candidate == nil {
			return target{}, stateCorrupt(killing.ID)
		}
		return u.candidateTarget(tgt, meta.LaunchIntent, recorded.Candidate)
	case session.KillTargetAllocated:
		if recorded.Storage == nil {
			return target{}, stateCorrupt(killing.ID)
		}
		storageValue := *recorded.Storage
		tgt.kind = killstore.TargetAllocated
		tgt.storage = &storageValue
		if recorded.Run != nil {
			built, err := u.prov.PlanFromRun(tgt.sessionID, meta.LaunchIntent, *recorded.Run)
			if err != nil {
				return target{}, err
			}
			tgt.run = recorded.Run
			tgt.plan = built
			tgt.hasPlan = true
			tgt.runtimeFiles = runtimeArtifacts(u.deps.Paths, recorded.Run.CandidateID,
				[]string{recorded.Run.MetadataFile, recorded.Run.ErrorFile})
			return tgt, nil
		}
		if recorded.StoppedResources == nil {
			return target{}, stateCorrupt(killing.ID)
		}
		resources := *recorded.StoppedResources
		tgt.stoppedResources = &resources
		tgt.runtimeFiles = runtimeArtifacts(u.deps.Paths, resources.CandidateID,
			[]string{resources.MetadataFile, resources.ErrorFile})
		return tgt, nil
	default:
		return target{}, stateCorrupt(killing.ID)
	}
}

// stateCorrupt 构造 killing state 目标证据不完整错误。
func stateCorrupt(sessionID string) *protocol.Error {
	return operational(session.CodeStateSchemaInvalid,
		"The killing session does not carry a usable deletion target",
		protocol.Object{"sessionId": sessionID, "reason": "kill-target-incomplete"})
}

// guardWorkspaces 实现多 workspace 共享保护。
//
// 只有“路径仍存在且 canonical identity 匹配”的绑定计入 active：orphan 不需要 --force，
// uncertain（permission/timeout/identity mismatch）在 commit 前已经由 proof 安全失败。
func (u *UseCase) guardWorkspaces(tgt target, proof attach.KillProof, force bool) error {
	if force || len(proof.ActivePaths) <= 1 {
		return nil
	}
	return sharedWorkspacesError(tgt.sessionID, len(proof.ActivePaths), proof.ActivePaths)
}

// validateTargetPaths 在 commit 之前校验全部删除候选路径的派生规则。
//
// 证明阶段就要拒绝不安全路径：一旦写进 killing，失败只能返回 SESSION_KILL_INCOMPLETE 并保留
// killing state，代价从“什么都没做”变成“session 卡在 killing”。
func (u *UseCase) validateTargetPaths(tgt target) error {
	if tgt.storage != nil {
		if verdict := verifyStorageOwnership(tgt.sessionID, *tgt.storage); verdict.Kind == removalUnsafe {
			return unsafePathError(tgt.sessionID, verdict.Reason)
		}
	}
	runtimeRoot := u.deps.Paths.RuntimeRoot()
	for _, file := range tgt.runtimeFiles {
		if !within(runtimeRoot, file) {
			return unsafePathError(tgt.sessionID, "RUNTIME_PATH_OUTSIDE_ROOT")
		}
	}
	statePath, err := u.deps.Repository.StatePath(tgt.sessionID)
	if err != nil {
		return err
	}
	sessionsRoot := filepath.Clean(u.deps.Paths.SessionsRoot())
	if filepath.Dir(filepath.Dir(statePath)) != sessionsRoot ||
		filepath.Base(filepath.Dir(statePath)) != tgt.sessionID ||
		filepath.Base(statePath) != "session.json" {
		return unsafePathError(tgt.sessionID, "STATE_PATH_OUTSIDE_ROOT")
	}
	operationsRoot := filepath.Clean(u.deps.Paths.OperationsRoot())
	operationsPath := filepath.Join(operationsRoot, tgt.sessionID)
	if filepath.Dir(operationsPath) != operationsRoot || filepath.Base(operationsPath) != tgt.sessionID {
		return unsafePathError(tgt.sessionID, "OPERATIONS_PATH_OUTSIDE_ROOT")
	}
	return nil
}

// proveAdmission 在 destructive mutation 之前证明本次目标属于本 Session。
//
// 返回值：owned root 是否仍需停止、记录的进程是否已被证明消失（用于 warning），以及失败原因。
// 任何失败都保持原 state 且零副作用。
func (u *UseCase) proveAdmission(ctx context.Context, state session.State, tgt target) (processState, bool, error) {
	// legacy metadata fallback 只允许保持 absent；出现即所有权异常，既不 signal 也不删除。
	if tgt.hasPlan {
		legacy, err := u.deps.Process.LegacyMetadataPresent(tgt.plan)
		if err != nil || legacy {
			return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "LEGACY_METADATA_PRESENT")
		}
	}
	switch typed := state.(type) {
	case *session.CreatingState:
		return u.proveCandidate(ctx, tgt, typed.Candidate)
	case *session.RecoveringNewState:
		return u.proveCandidate(ctx, tgt, typed.Candidate)
	case *session.StartingState:
		return u.proveCandidate(ctx, tgt, &typed.Candidate)
	case *session.RecoveringStartState:
		return u.proveCandidate(ctx, tgt, &typed.Candidate)
	case *session.RunningState:
		return u.proveRun(ctx, tgt, &typed.CurrentRun, false)
	case *session.StoppingState:
		if hasStopCheckpoint(typed.Operation.Checkpoints, session.StopProcessGone) {
			// stop 已证明记录的主进程消失；不重查 nonce，但仍提示子孙可能残留。
			return processAbsent, true, nil
		}
		return u.proveRun(ctx, tgt, &typed.Operation.TargetRun, false)
	case *session.RecoveringStopState:
		if hasStopCheckpoint(typed.Operation.Checkpoints, session.StopProcessGone) {
			return processAbsent, true, nil
		}
		return u.proveRun(ctx, tgt, &typed.Operation.TargetRun, false)
	case *session.StoppedState:
		// 没有进程需要证明：clean stopped 只验证 storage/path 归属，storage 目录已由 stop 保留。
		return processAbsent, false, nil
	default:
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "LIFECYCLE_NOT_PROVABLE")
	}
}

// proveResume 是 commit 之后的进程观察，不重做 admission。
func (u *UseCase) proveResume(ctx context.Context, killing *session.KillingState, tgt target) (processState, bool, error) {
	if tgt.unallocated || !tgt.hasPlan {
		return processAbsent, false, nil
	}
	if killResources(killing.Operation.Resources).Process.Terminal() {
		return processAbsent, false, nil
	}
	if tgt.run != nil {
		return u.proveRun(ctx, tgt, tgt.run, true)
	}
	if tgt.candidate != nil {
		return u.proveCandidateResume(ctx, tgt, tgt.candidate)
	}
	return processAbsent, false, nil
}

// proveRun 证明（或否认）端口上的实例仍属于本次 run。
//
// committed=false 是准入分支：记录的 PID 已 missing 时必须再确认端口不再以本次 nonce 应答，才算
// “进程已消失”；committed=true 是恢复分支：kill 的授权已经取得，missing/reused 直接当作没有 owned
// root，不再用 nonce 拒绝（否则会永久卡在 killing）。
func (u *UseCase) proveRun(ctx context.Context, tgt target, run *session.CurrentRun, committed bool) (processState, bool, error) {
	switch u.deps.Identity.Compare(run.ProcessStartID, process.ObserveWithRetry(ctx, u.deps.Identity, run.APIPID, process.RetryOptions{Now: u.deps.Clock.Now, Wait: u.deps.IdentityWait}).Observation).Status {
	case process.ComparisonMissing:
		if !committed && u.stillServesNonce(ctx, run.Proxy.Port, run.IdentityKey, run.IdentityNonce) {
			return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "PROCESS_GONE_IDENTITY_STILL_SERVED")
		}
		return processAbsent, true, nil
	case process.ComparisonSame:
		return u.proveLivePlan(ctx, tgt)
	case process.ComparisonReused:
		if committed {
			return processAbsent, true, nil
		}
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "PID_REUSED")
	default:
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "PROCESS_IDENTITY_UNKNOWN")
	}
}

// proveCandidate 是 candidate 目标的准入证明。
func (u *UseCase) proveCandidate(ctx context.Context, tgt target, candidate *session.CandidateAttempt) (processState, bool, error) {
	if candidate == nil {
		// reserved creating：还没有任何进程或 storage。
		return processAbsent, false, nil
	}
	switch candidate.Stage {
	case session.CandidateStagePlanned:
		// 还没有 spawn：config/metadata/error/storage 必须都不存在，否则归属无法证明。
		// “无法检查”（权限、路径过长等）不等于“已存在”，两者必须给出不同 reasonCode，
		// 否则 Agent 会去清理根本不存在的 artifact。
		if err := u.deps.Process.CheckCandidateArtifactsAbsent(tgt.plan); err != nil {
			return processAbsent, false, ownershipUnprovenError(tgt.sessionID, candidateArtifactReason(err))
		}
		return processAbsent, false, nil
	case session.CandidateStageSpawnStarted:
		// spawn-started 之后崩溃时没有观察到 API PID：本包不做 token-scoped discovery，
		// 因此 fail closed，绝不猜 signal。
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "CANDIDATE_SPAWN_UNOBSERVED")
	default:
		return u.proveCandidateObserved(ctx, tgt, candidate, false)
	}
}

// proveCandidateResume 是 commit 之后的 candidate 观察。
func (u *UseCase) proveCandidateResume(ctx context.Context, tgt target, candidate *session.CandidateAttempt) (processState, bool, error) {
	switch candidate.Stage {
	case session.CandidateStagePlanned:
		return processAbsent, false, nil
	case session.CandidateStageSpawnStarted:
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "CANDIDATE_SPAWN_UNOBSERVED")
	default:
		return u.proveCandidateObserved(ctx, tgt, candidate, true)
	}
}

// proveCandidateObserved 用 candidate 的 observed identity 证明 owned root。
func (u *UseCase) proveCandidateObserved(
	ctx context.Context,
	tgt target,
	candidate *session.CandidateAttempt,
	committed bool,
) (processState, bool, error) {
	if candidate.APIPID == nil || candidate.ProcessStartID == nil {
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "CANDIDATE_EVIDENCE_INCOMPLETE")
	}
	if !tgt.hasPlan {
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "CANDIDATE_PLAN_UNAVAILABLE")
	}
	switch u.deps.Identity.Compare(*candidate.ProcessStartID, process.ObserveWithRetry(ctx, u.deps.Identity, *candidate.APIPID, process.RetryOptions{Now: u.deps.Clock.Now, Wait: u.deps.IdentityWait}).Observation).Status {
	case process.ComparisonMissing:
		if !committed && u.stillServesNonce(ctx, tgt.plan.Port, tgt.plan.IdentityKey, tgt.plan.IdentityNonce) {
			return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "PROCESS_GONE_IDENTITY_STILL_SERVED")
		}
		return processAbsent, true, nil
	case process.ComparisonSame:
		return u.proveLivePlan(ctx, tgt)
	case process.ComparisonReused:
		if committed {
			return processAbsent, true, nil
		}
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "PID_REUSED")
	default:
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "PROCESS_IDENTITY_UNKNOWN")
	}
}

// proveLivePlan 执行 proc 的完整组合证明（nonce 守卫在里面）。
func (u *UseCase) proveLivePlan(ctx context.Context, tgt target) (processState, bool, error) {
	client, err := u.deps.ControlClient(tgt.plan.Port)
	if err != nil {
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, "CONTROL_CLIENT_UNAVAILABLE")
	}
	proofCtx, cancel := context.WithTimeout(ctx, u.deps.Limits.ProofDeadline)
	defer cancel()
	if _, failure := u.deps.Process.ProveOwnership(proofCtx, tgt.plan, client); failure != nil {
		// control unreachable 时不做本机 fallback：proc.Stop 的证明链要求
		// control API 可用，因此这里也 fail closed，不猜 signal。
		return processAbsent, false, ownershipUnprovenError(tgt.sessionID, failure.Reason)
	}
	return processLive, false, nil
}

// stillServesNonce 判断旧端口是否仍以本次 run 的 identity nonce 应答。
//
// 这是“记录的 PID 已消失”分支的必要条件：端口还在服务同一个 nonce，说明这次 incarnation 仍有活着
// 的部分，不能把它当成已经死光。
func (u *UseCase) stillServesNonce(ctx context.Context, port int, identityKey, nonce string) bool {
	client, err := u.deps.ControlClient(port)
	if err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, u.deps.Limits.ProbeTimeout)
	defer cancel()
	value, present, failure := client.IdentityValue(probeCtx, identityKey)
	return failure == nil && present && value == nonce
}

// hasStopCheckpoint 判断 stop 的追加式 checkpoint 中是否已有某项。
func hasStopCheckpoint(checkpoints []session.StoppingStage, stage session.StoppingStage) bool {
	for _, checkpoint := range checkpoints {
		if checkpoint == stage {
			return true
		}
	}
	return false
}

// 编译期断言：生产适配器必须已经实现 kill 需要的进程端口。
var _ WhistleProcess = provision.ProcAdapter{}

// candidateArtifactReason 把 spawn 前 artifact 检查的失败折算成稳定 reasonCode。
//
// 只有“确实已存在”才是 CANDIDATE_ARTIFACTS_PRESENT；无法检查与文件名超限都是无法证明归属的
// 环境事实，必须能与其他原因区分。
func candidateArtifactReason(err error) string {
	var tooLong *plan.ArtifactNameTooLongError
	if errors.As(err, &tooLong) {
		return "RUNTIME_PATH_TOO_LONG"
	}
	var inspect *proc.ArtifactInspectError
	if errors.As(err, &inspect) {
		return "CANDIDATE_ARTIFACTS_UNVERIFIED"
	}
	return "CANDIDATE_ARTIFACTS_PRESENT"
}
