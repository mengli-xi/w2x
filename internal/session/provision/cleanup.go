package provision

import (
	"context"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// CleanupOptions 是一次 candidate 清理的输入。
type CleanupOptions struct {
	// Plan 是产生该 candidate 的启动计划（由 state 身份重建，不是磁盘上的任意路径）。
	Plan plan.Plan
	// RemoveStorage 决定是否删除本次的 Whistle storage 目录。
	//
	// 新建失败时必须删除（本次 candidate 独占的新 storage）；重启失败时永远不得删除（storage 是跨
	// stop/start 复用的不可变资源，删掉等于丢历史与规则）。
	RemoveStorage bool
	// MilestoneEstablished 报告 candidate 是否已建立 port ownership milestone。
	//
	// milestone 之前所有权证明不成立时不能调用 `w2 stop`，只能在回滚预算内等待 metadata 记录的
	// PID 自然退出。
	MilestoneEstablished func() bool
	// PersistStep 追加 cleanup checkpoint；失败按本地状态边界错误处理。
	PersistStep func(step session.CandidateCleanupStep) error
}

// CleanupOutcome 是一次 candidate 清理的结论。
type CleanupOutcome struct {
	// Complete 表示进程已证明消失、owned artifacts（按选项还包括 storage）已删除。
	Complete bool
	// Residuals 是仍未证明清理完成的资源。
	Residuals []session.Residual
}

// Cleanup 在独立的回滚 deadline 内清理一个 candidate。
//
// 顺序与 CandidateCleanupSteps 一致：process-stop-invoked → whistle-gone → config-removed →
// error-removed → metadata-removed →（可选）storage-removed，每完成一步先追加 durable checkpoint
// 再做下一步。清理只处理本次计划拥有的精确路径，并用 internal/process 的 birth identity 判断
// 进程是否仍在：
//   - metadata 缺失：本次候选从未写出 ownership 证据，删除本 candidate 的 config/error/storage；
//   - metadata 存在且记录的 PID 全部 missing：进程已退出，可以直接删除 owned artifacts；
//   - 仍有 live PID：必须通过 proc.Stop 的完整所有权证明（nonce + metadata + API PID）才发信号；
//     证明失败时保留 residual，绝不 signal 未证明的 PID。
func (d Deps) Cleanup(parent context.Context, options CleanupOptions) (CleanupOutcome, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), d.Limits.RollbackDeadline)
	defer cancel()
	p := options.Plan

	legacy, err := d.Process.LegacyMetadataPresent(p)
	if err != nil {
		return incompleteCleanup(ArtifactResidual(session.ResidualStartingMetadata,
			"LEGACY_METADATA_UNREADABLE", &p.LegacyMetadataFallbackFile)), nil
	}
	if legacy {
		// legacy fallback 只允许保持 absent；出现时无法证明归属，也不归 w2x 删除。
		return incompleteCleanup(ArtifactResidual(session.ResidualStartingMetadata,
			"LEGACY_METADATA_PRESENT", &p.LegacyMetadataFallbackFile)), nil
	}

	metadata, present, err := d.Process.ReadStartingMetadata(p)
	if err != nil {
		return incompleteCleanup(ArtifactResidual(session.ResidualStartingMetadata,
			"METADATA_UNREADABLE", &p.MetadataFile)), nil
	}
	if present && (metadata.Main != p.ExpectedMain || metadata.Storage != p.Storage) {
		return incompleteCleanup(ArtifactResidual(session.ResidualStartingMetadata,
			"METADATA_MISMATCH", &p.MetadataFile)), nil
	}
	livePID := 0
	recordedPIDs := []int{}
	if present {
		for _, pid := range MetadataPIDs(metadata) {
			recordedPIDs = append(recordedPIDs, pid)
			observation := process.ObserveWithRetry(ctx, d.Identity, pid, process.RetryOptions{Now: d.Clock.Now, Wait: d.IdentityWait}).Observation
			switch observation.Status {
			case process.StatusMissing:
			case process.StatusLive:
				if livePID == 0 {
					livePID = pid
				}
			default:
				return incompleteCleanup(ProcessResidual(pid, "process-identity-unknown")), nil
			}
		}
	}
	milestone := options.MilestoneEstablished != nil && options.MilestoneEstablished()
	if livePID != 0 {
		if err := persistStep(options.PersistStep, session.CleanupProcessStopInvoked); err != nil {
			return CleanupOutcome{}, err
		}
		client, clientErr := d.ControlClient(p.Port)
		if clientErr != nil {
			return incompleteCleanup(ProcessResidual(livePID, "control-client-unavailable")), nil
		}
		result, stopErr := d.Process.Stop(ctx, p, client)
		switch {
		case stopErr == nil && result.Complete:
			// stop 已删除 config/metadata/error；后面的逐项删除是幂等的 Absent 检查。
		case !milestone && !result.Proven && d.waitForRecordedExit(ctx, recordedPIDs):
			// ownership milestone 之前不得调用 `w2 stop` 破坏归属；只有在“证明不成立”且 metadata
			// 记录的 PID 全部自然退出时才允许继续删除 owned artifacts。
			//
			// 证明成立（Proven=true）但 Stop 报告 Complete=false 时，residual 描述的是 Stop 自己观察到的
			// 未确认事实（子孙进程仍存活、artifact 未删除、nonce 仍在服务等）。此时即使 metadata 记录的
			// PID 已经消失，也不能把它当成清理完成：那会丢掉 residual、删掉仍需要的 storage，并把
			// “无法证明清理完成”伪装成 Complete=true。
		case stopErr != nil:
			return incompleteCleanup(ProcessResidual(livePID, "stop-command-failed")), nil
		default:
			residuals := MapProcResiduals(result.Residuals)
			if len(residuals) == 0 {
				// Stop 既没有证明完整、也没有给出具体 residual：至少保留本次观察到的 live PID，
				// 不能让 needs-recovery 变成“没有 residual 但也没清理完”的不可诊断状态。
				residuals = []session.Residual{ProcessResidual(livePID, "ownership-unproven")}
			}
			return CleanupOutcome{Residuals: residuals}, nil
		}
	}
	if err := persistStep(options.PersistStep, session.CleanupWhistleGone); err != nil {
		return CleanupOutcome{}, err
	}

	residuals := []session.Residual{}
	for _, artifact := range []struct {
		step session.CandidateCleanupStep
		kind session.ResidualKind
		path string
	}{
		{session.CleanupConfigRemoved, session.ResidualConfig, p.ConfigPath},
		{session.CleanupErrorRemoved, session.ResidualStartingError, p.ErrorFile},
		{session.CleanupMetadataRemoved, session.ResidualStartingMetadata, p.MetadataFile},
	} {
		removal := proc.RemoveOwnedFile(artifact.path)
		switch removal.Status {
		case proc.RemovalRemoved, proc.RemovalAbsent:
			if err := persistStep(options.PersistStep, artifact.step); err != nil {
				return CleanupOutcome{}, err
			}
		default:
			path := artifact.path
			residuals = append(residuals, session.Residual{
				Kind: artifact.kind, ReasonCode: removal.Reason, Path: &path,
			})
		}
	}

	if options.RemoveStorage {
		info, statErr := storage.LstatIfPresent(p.StorageDir)
		switch {
		case statErr != nil:
			residuals = append(residuals, ArtifactResidual(session.ResidualWhistleStorage, "STORAGE_UNREADABLE", &p.StorageDir))
		case info != nil:
			if removeErr := storage.RemoveOwnedDirectory(p.StorageDir); removeErr != nil {
				residuals = append(residuals, ArtifactResidual(session.ResidualWhistleStorage, "STORAGE_REMOVE_FAILED", &p.StorageDir))
			}
		}
		if len(residuals) == 0 {
			if err := persistStep(options.PersistStep, session.CleanupStorageRemoved); err != nil {
				return CleanupOutcome{}, err
			}
		}
	}
	if len(residuals) != 0 {
		return CleanupOutcome{Residuals: CapResiduals(residuals)}, nil
	}
	return CleanupOutcome{Complete: true}, nil
}

// persistStep 通过回调记录一个 cleanup checkpoint。
func persistStep(persist func(session.CandidateCleanupStep) error, step session.CandidateCleanupStep) error {
	if persist == nil {
		return nil
	}
	if err := persist(step); err != nil {
		return &LocalError{Err: err}
	}
	return nil
}

// waitForRecordedExit 在回滚预算内等待 metadata 记录的 PID 全部消失。
//
// 它只做 observation，不发信号；返回 false 表示预算内仍有 live/unknown PID，调用方必须保留 residual。
func (d Deps) waitForRecordedExit(ctx context.Context, pids []int) bool {
	for {
		allGone := true
		for _, pid := range pids {
			if process.ObserveWithRetry(ctx, d.Identity, pid, process.RetryOptions{Now: d.Clock.Now, Wait: d.IdentityWait}).Observation.Status != process.StatusMissing {
				allGone = false
				break
			}
		}
		if allGone {
			return true
		}
		if !Sleep(ctx, d.Limits.MetadataPollInterval) {
			return false
		}
	}
}

// incompleteCleanup 构造“已知 residual、清理不完整”的结果。
func incompleteCleanup(residuals ...session.Residual) CleanupOutcome {
	return CleanupOutcome{Residuals: CapResiduals(residuals)}
}
