package proc

import (
	"context"
	"errors"
	"fmt"
	"syscall"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
)

// ResidualKind 是未清理资源的封闭分类。
type ResidualKind string

const (
	// ResidualProcess 表示仍有未能证明已退出的进程。
	ResidualProcess ResidualKind = "process"
	// ResidualArtifact 表示仍有未删除的 owned 文件。
	ResidualArtifact ResidualKind = "artifact"
)

// Residual 是一条无法确认清理完成的资源。
type Residual struct {
	// Kind 是资源类型。
	Kind ResidualKind
	// Target 是稳定标签或 PID 字符串；不包含 nonce/config 内容。
	Target string
	// Reason 是稳定原因码。
	Reason string
}

// StopResult 是 stop 的完整结果。
//
// Complete 只有在所有权证明成立、子孙与主进程都被确认退出、且 owned artifacts 全部删除后才为
// true。子孙仅指本次快照中已证明的集合，不包含快照之后新起的进程。无法确认时返回 residual。
type StopResult struct {
	Complete bool
	Proven   bool
	MainPID  int
	// Signaled 是按叶子到根顺序实际发送过 SIGTERM 的 PID。
	Signaled []int
	// Skipped 是 signal 前已确认消失的 PID。
	Skipped []int
	// Removed 是成功删除的 artifact 标签。
	Removed []string
	// Residuals 是仍存在或无法确认的资源。
	Residuals []Residual
	// StopCommand 是 storage-scoped `w2 stop` 的有界诊断结果。
	StopCommand *ProcessResult
	// Reason 是整体失败的首要原因码；Complete 时为 empty。
	Reason string
}

// Stop 安全停止一个已证明归属的托管 Whistle。
//
// 顺序固定：证明所有权 → 发现一次子孙并复核 lineage 后 SIGTERM → `w2 stop -S <storage>` →
// 有界确认主 PID 与已 signal 子孙退出 → 删除 config/metadata/error。证明失败不发 signal。
//
// 不冻结主进程，避免 stop CLI 被 SIGKILL 后把 Whistle 永久留在 T 状态。快照外新起的 pfork
// 不追踪，由 Whistle 的心跳超时自行退出；Complete 不承诺这部分进程已消失。
func (a *Adapter) Stop(ctx context.Context, p plan.Plan, client *control.Client) (StopResult, error) {
	if p.Storage == "" {
		return StopResult{}, protocol.NewError(protocol.CategoryInternal, "SESSION_PROCESS_GUARD_FAILED",
			"Whistle stop requires explicit storage", protocol.Object{})
	}
	if err := p.Validate(); err != nil {
		return StopResult{}, protocol.NewError(protocol.CategoryInternal, "SESSION_PROCESS_GUARD_FAILED",
			"Managed Whistle plan is invalid", protocol.Object{})
	}

	ownership, failure := a.ProveOwnership(ctx, p, client)
	if failure != nil {
		result := StopResult{
			Proven:    false,
			Residuals: unremovedArtifacts(p, "OWNERSHIP_UNPROVEN"),
			Reason:    failure.Reason,
		}
		if ownership.MainPID > 0 {
			result.MainPID = ownership.MainPID
			result.Residuals = append(result.Residuals, Residual{
				Kind:   ResidualProcess,
				Target: formatPID(ownership.MainPID),
				Reason: failure.Reason,
			})
		}
		return result, nil
	}

	result := StopResult{Proven: true, MainPID: ownership.MainPID}
	if _, metadataFailure := checkMetadataBinding(p); metadataFailure != nil {
		result.Residuals = append(result.Residuals, Residual{
			Kind:   ResidualArtifact,
			Target: "starting-metadata",
			Reason: metadataFailure.Reason,
		})
		result.Reason = metadataFailure.Reason
		return result, nil
	}
	state := &descendantStopState{
		root:        ownership.MainPID,
		rootStartID: ownership.MainStartID,
	}
	if aborted := a.stopTree(ctx, p, ownership, state, &result); aborted {
		return result, nil
	}

	gone, reason := a.waitForExit(ctx, ownership.MainPID, ownership.MainStartID)
	if !gone {
		result.Residuals = append(result.Residuals, Residual{
			Kind:   ResidualProcess,
			Target: formatPID(ownership.MainPID),
			Reason: reason,
		})
		result.Reason = reason
		return result, nil
	}

	result.Residuals = append(result.Residuals, a.waitForDescendants(ctx, state.signaled)...)

	// 子孙无法确认退出时不继续删除 artifacts。w2 stop 可能已自行删除 metadata，不能据此
	// 把未确认的子孙当成已退出；后续命令按持久状态中的主进程证据收敛。
	if len(result.Residuals) != 0 {
		result.Reason = result.Residuals[0].Reason
		return result, nil
	}

	// 主 PID 已消失后 nonce 仍有响应，说明还有同 identity 的部分在服务；同样不能删除 metadata。
	if nonce, present, failure := client.IdentityValue(ctx, p.IdentityKey); failure == nil && present && nonce == p.IdentityNonce {
		result.Residuals = append(result.Residuals, Residual{
			Kind:   ResidualProcess,
			Target: "identity",
			Reason: "instance-still-serving",
		})
		result.Reason = "instance-still-serving"
		return result, nil
	}

	legacyPresent, err := LegacyMetadataPresent(p)
	if err != nil {
		result.Residuals = append(result.Residuals, Residual{Kind: ResidualArtifact, Target: "legacy-metadata", Reason: "LEGACY_METADATA_UNREADABLE"})
		result.Reason = "LEGACY_METADATA_UNREADABLE"
		return result, nil
	}
	if legacyPresent {
		result.Residuals = append(result.Residuals, Residual{Kind: ResidualArtifact, Target: "legacy-metadata", Reason: "LEGACY_METADATA_PRESENT"})
		result.Reason = "LEGACY_METADATA_PRESENT"
		return result, nil
	}

	removed, removeResiduals := removeCandidateArtifacts(p)
	result.Removed = removed
	result.Residuals = append(result.Residuals, removeResiduals...)
	result.Complete = len(result.Residuals) == 0
	if !result.Complete {
		result.Reason = result.Residuals[0].Reason
	}
	return result, nil
}

// descendantStopState 只保存本次快照证明与已 signal 的子孙，不跨调用持久化。
type descendantStopState struct {
	root        int
	rootStartID string
	signaled    []targetProof
}

// stopTree 只发现一次子孙，保留 signal 前的 lineage 复核，再执行 storage-scoped stop。
//
// 先停子孙能复用现有 parent-chain 守卫；主进程退出后 PPID 会变化，不能再按 lineage 复核。
// 复核快照只检查已选集合，不把新子孙加入信号范围。
func (a *Adapter) stopTree(
	ctx context.Context,
	p plan.Plan,
	ownership Ownership,
	state *descendantStopState,
	result *StopResult,
) bool {
	if failure := a.stopDescendantsOnce(ctx, state, result); failure != nil {
		result.Residuals = append(result.Residuals, *failure)
		result.Reason = failure.Reason
		return true
	}

	if _, metadataFailure := checkMetadataBinding(p); metadataFailure != nil {
		result.Residuals = append(result.Residuals, Residual{
			Kind:   ResidualArtifact,
			Target: "starting-metadata",
			Reason: metadataFailure.Reason,
		})
		result.Reason = metadataFailure.Reason
		return true
	}
	// 不冻结后，子孙收尾期间主进程可能退出或 PID 被复用。starting 会按 metadata 发信号，
	// 因此调用前再核对 birth；unknown 也不能把旧 PID 交给 w2 stop。
	comparison := a.identity.Compare(ownership.MainStartID, a.observe(ctx, ownership.MainPID))
	if comparison.Status != process.ComparisonSame {
		reason := "main-identity-changed"
		if comparison.Status == process.ComparisonMissing || comparison.Status == process.ComparisonReused {
			reason = "main-exit-unconfirmed"
		}
		result.Residuals = append(result.Residuals, Residual{
			Kind: ResidualProcess, Target: formatPID(ownership.MainPID), Reason: reason,
		})
		result.Reason = reason
		return true
	}
	stopResult, stopErr := a.stopCommand(ctx, p)
	if stopErr != nil {
		result.Residuals = append(result.Residuals, Residual{
			Kind:   ResidualProcess,
			Target: formatPID(ownership.MainPID),
			Reason: "stop-command-unavailable",
		})
		result.Reason = "stop-command-unavailable"
		return true
	}
	result.StopCommand = &stopResult
	return false
}

// stopDescendantsOnce 发现一次子孙，证明并复核 PPID 链与 birth 后按叶子到根发送 SIGTERM。
//
// 无法证明时中止 stop，保留现场；复核快照不用于发现新目标。
func (a *Adapter) stopDescendantsOnce(
	ctx context.Context,
	state *descendantStopState,
	result *StopResult,
) *Residual {
	rows, err := a.topology.Snapshot(ctx)
	if err != nil {
		reason := topologyError(err)
		return &Residual{Kind: ResidualProcess, Target: formatPID(state.root), Reason: reason}
	}
	// root 必须仍在快照里且 birth token 不变；否则子孙可能已被 reparent，
	// 继续按 root 为空集合清理会漏掉孤儿并错误地返回 Complete。
	if !containsPID(rows, state.root) {
		return &Residual{Kind: ResidualProcess, Target: formatPID(state.root), Reason: "root-missing"}
	}
	if a.identity.Compare(state.rootStartID, a.observe(ctx, state.root)).Status != process.ComparisonSame {
		return &Residual{Kind: ResidualProcess, Target: formatPID(state.root), Reason: "root-identity-unknown"}
	}
	candidates := CollectDescendants(rows, state.root)
	if len(candidates) == 0 {
		return nil
	}
	proofs := make([]targetProof, 0, len(candidates))
	for _, pid := range candidates {
		proof, status, reason := a.proveLineage(ctx, rows, pid, state.root, state.rootStartID)
		switch status {
		case proofMissing:
			result.Skipped = append(result.Skipped, pid)
		case proofResidual:
			return &Residual{Kind: ResidualProcess, Target: formatPID(pid), Reason: reason}
		case proofVerified:
			proofs = append(proofs, proof)
		}
	}
	if len(proofs) == 0 {
		return nil
	}
	// 采集 lineage 用的 snapshot 在发 signal 之前已经过期：parent 关系可能在证明与 signal 之间
	// 变化。重新取一次进程表再复核 PPID，才能发现“证明时还成立、signal 时已不成立”的
	// parent-changed 与 ancestor-missing；同一份旧 snapshot 复核等于什么都没复核。
	signalRows, err := a.topology.Snapshot(ctx)
	if err != nil {
		reason := topologyError(err)
		return &Residual{Kind: ResidualProcess, Target: formatPID(state.root), Reason: reason}
	}
	for _, proof := range proofs {
		status, reason := a.recheckProof(ctx, signalRows, proof, state.root, state.rootStartID)
		switch status {
		case proofMissing:
			result.Skipped = append(result.Skipped, proof.PID)
			continue
		case proofResidual:
			return &Residual{Kind: ResidualProcess, Target: formatPID(proof.PID), Reason: reason}
		}
		if err := a.signals(proof.PID, syscall.SIGTERM); err != nil {
			if isMissingProcessError(err) {
				result.Skipped = append(result.Skipped, proof.PID)
				continue
			}
			return &Residual{Kind: ResidualProcess, Target: formatPID(proof.PID), Reason: "signal-failed"}
		}
		state.signaled = append(state.signaled, proof)
		result.Signaled = append(result.Signaled, proof.PID)
	}
	return nil
}

// waitForDescendants 在一个共享退出窗口内确认已 signal 的集合，不重新取表、不重复 signal。
//
// missing/reused 证明旧进程已退出；unknown 保留最后的未确认事实。窗口耗尽才报告 residual，
// 避免把 SIGTERM 后尚未获调度的正常子进程立刻报成顽固残留。
func (a *Adapter) waitForDescendants(ctx context.Context, proofs []targetProof) []Residual {
	exitCtx, cancel := context.WithTimeout(ctx, a.exitTime)
	defer cancel()
	deadline := a.now().Add(a.exitTime)
	pending := append([]targetProof(nil), proofs...)
	last := make(map[int]process.ComparisonStatus, len(pending))
	for len(pending) > 0 && a.now().Before(deadline) && exitCtx.Err() == nil {
		next := pending[:0]
		for _, proof := range pending {
			read := process.ObserveWithRetry(exitCtx, a.identity, proof.PID,
				process.RetryOptions{Now: a.now, Wait: a.sleep, Deadline: deadline})
			if read.Attempts > 0 {
				last[proof.PID] = a.identity.Compare(proof.StartID, read.Observation).Status
			}
			switch last[proof.PID] {
			case process.ComparisonMissing, process.ComparisonReused:
			default:
				next = append(next, proof)
			}
		}
		pending = next
		if len(pending) > 0 && !a.sleep(exitCtx, a.pollPeriod) {
			break
		}
	}
	residuals := make([]Residual, 0, len(pending))
	for _, proof := range pending {
		reason := "descendant-exit-unconfirmed"
		if last[proof.PID] == process.ComparisonSame && ctx.Err() == nil {
			reason = "descendant-still-alive"
		}
		residuals = append(residuals, Residual{Kind: ResidualProcess, Target: formatPID(proof.PID), Reason: reason})
	}
	return residuals
}

// containsPID 判断进程表里是否还有该 PID。
//
// 只用于确认 root 仍存在；不参与 lineage 判断。
func containsPID(rows []ProcessRow, pid int) bool {
	for _, row := range rows {
		if row.PID == pid {
			return true
		}
	}
	return false
}

// waitForExit 轮询主 PID 的 birth identity，直到 missing/reused 或超时。
//
// reused 等价于旧进程已不存在；unknown 必须继续等待，不能当成退出。
func (a *Adapter) waitForExit(ctx context.Context, pid int, startID string) (bool, string) {
	exitCtx, cancel := context.WithTimeout(ctx, a.exitTime)
	defer cancel()
	deadline := a.now().Add(a.exitTime)
	last := process.Comparison{Status: process.ComparisonUnknown}
	// 到期后不再发起一次注定为 unknown 的采集，否则会覆盖窗口内最后的 live 事实，
	// 把 main-still-alive 错报成 main-exit-unconfirmed。重读与轮询共用同一个截止点。
	for a.now().Before(deadline) && exitCtx.Err() == nil {
		read := process.ObserveWithRetry(exitCtx, a.identity, pid, process.RetryOptions{Now: a.now, Wait: a.sleep, Deadline: deadline})
		if read.Attempts > 0 {
			last = a.identity.Compare(startID, read.Observation)
		}
		switch last.Status {
		case process.ComparisonMissing, process.ComparisonReused:
			return true, ""
		}
		if ctx.Err() != nil || !a.sleep(exitCtx, a.pollPeriod) {
			break
		}
	}
	if ctx.Err() == nil && last.Status == process.ComparisonSame {
		return false, "main-still-alive"
	}
	return false, "main-exit-unconfirmed"
}

// unremovedArtifacts 列出尚未删除的 owned artifact，供证明失败时的 residual 使用。
func unremovedArtifacts(p plan.Plan, reason string) []Residual {
	var residuals []Residual
	for _, artifact := range candidateArtifacts(p) {
		info, err := storage.LstatIfPresent(artifact.path)
		if err != nil {
			residuals = append(residuals, Residual{Kind: ResidualArtifact, Target: artifact.name, Reason: "ARTIFACT_UNREADABLE"})
			continue
		}
		if info == nil {
			continue
		}
		residuals = append(residuals, Residual{Kind: ResidualArtifact, Target: artifact.name, Reason: reason})
	}
	return residuals
}

// isMissingProcessError 判断 signal 失败是否明确表示 PID 不存在。
func isMissingProcessError(err error) bool {
	return errors.Is(err, syscall.ESRCH)
}

// String 便于测试输出稳定的 residual 描述。
func (r Residual) String() string {
	return fmt.Sprintf("%s:%s:%s", r.Kind, r.Target, r.Reason)
}
