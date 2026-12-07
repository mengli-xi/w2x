package provision

import (
	"context"
	"errors"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// 启动阶段身份读取结果进入 error details 的稳定 `status` 标签。
const (
	// identityStatusMissing 表示 PID 已经不存在：进程在端口归属证明之后退出（或 PID 被复用）。
	identityStatusMissing = "missing"
	// identityStatusUnknown 表示平台数据暂时不可用，且重试后仍未知。
	identityStatusUnknown = "unknown"
	// identityStatusUnknownScheme 表示 live token 的 scheme 不受支持：重试不会改变结果。
	identityStatusUnknownScheme = "unknown-scheme"
)

// Persist 是 candidate checkpoint 的持久化回调。
//
// 用例层负责把它落到具体的 state variant（creating/starting）并做 revision CAS；本包只保证
// “先 durable 写、再做该阶段的外部 effect”的顺序。
type Persist func(stage session.CandidateStage, attempt *session.CandidateAttempt) error

// LaunchOptions 是一次 candidate 启动的全部输入。
type LaunchOptions struct {
	// Plan 是本次 candidate 的完整启动计划。
	Plan plan.Plan
	// Index 是该 candidate 在本次创建调用内的尝试序号（0..MaxCandidateCount-1）。
	//
	// 它与 retiredCandidates 的长度无关：崩溃重试会先退休上一次调用的 candidate，再重新从 0 开始
	// 计数，否则一次 reconcile 就可能吃掉本次调用的全部尝试预算。
	Index int
	// Deadline 是本次启动的单调截止时间（所有 candidate 共享）。
	Deadline time.Time
	// Planned 是调用方已经持久化的 candidate-planned 证据。
	//
	// 非 nil 表示 state 在写配置/spawn 之前就已经带着完整计划落盘（重启路径必须如此），本包不再
	// 重复写 planned checkpoint，也不会重新做“artifact 全部不存在”的检查。
	Planned *session.CandidateAttempt
	// Persist 持久化后续 checkpoint；失败按本地状态边界错误处理。
	Persist Persist
}

// LaunchOutcome 是一次 candidate 启动的结论。
type LaunchOutcome struct {
	// Candidate 是最后成功持久化的 candidate 证据（preflight 阶段）。
	Candidate *session.CandidateAttempt
	// ConfigRetained 表示 generated config 未能删除；它不改变启动结果，只作为 warning 上浮。
	ConfigRetained bool
}

// Launch 执行一个 candidate 从 planned 到 preflight 的全部步骤。
//
// checkpoint 顺序固定：candidate-planned → spawn-started → spawn-observed → preflight。每步先写
// durable state 再做该阶段的外部 effect：spawn 之前的 checkpoint 保证崩溃后不会把“可能已经启动”
// 的候选当成未触碰的计划重复 spawn。
//
// 返回的错误要么是 ContextError/HandshakeError/OperationalError（外部失败，调用方需要回滚），
// 要么是 *CollisionError（milestone 之前的端口碰撞，仅自动端口模式可以换端口重试），要么是
// *LocalError（状态写入失败，调用方必须保留现场）。本函数不做回滚：清理与 needs-recovery 的
// 策略属于用例层。
func (d Deps) Launch(ctx context.Context, options LaunchOptions) (LaunchOutcome, error) {
	p := options.Plan
	if err := d.Process.EnsureRuntimeDirs(p); err != nil {
		return LaunchOutcome{Candidate: options.Planned}, OperationalError(session.CodeStateIOFailed,
			"Whistle runtime directories could not be prepared",
			protocol.Object{"operation": "ensure-runtime-dirs", "reasonCode": "RUNTIME_DIRS_FAILED"})
	}
	planned := options.Planned
	if planned == nil {
		// spawn 前必须证明 config/canonical metadata/legacy fallback/error file/storage 都不存在：
		// 否则这次 spawn 可能读到别人的 artifact，或之后的 stop 证明指向另一个实例。
		if err := d.Process.CheckCandidateArtifactsAbsent(p); err != nil {
			return LaunchOutcome{}, candidateArtifactError(p, err)
		}
		planned = &session.CandidateAttempt{
			Stage:      session.CandidateStagePlanned,
			Plan:       CandidatePlanFrom(p, options.Index),
			PreparedAt: d.Now(),
		}
		if err := options.Persist(session.CandidateStagePlanned, planned); err != nil {
			return LaunchOutcome{}, &LocalError{Err: err}
		}
	}
	outcome := LaunchOutcome{Candidate: planned}

	spawnedAt := d.Now()
	started := &session.CandidateAttempt{
		Stage:      session.CandidateStageSpawnStarted,
		Plan:       planned.Plan,
		PreparedAt: planned.PreparedAt,
		SpawnedAt:  &spawnedAt,
	}
	if err := options.Persist(session.CandidateStageSpawnStarted, started); err != nil {
		return outcome, &LocalError{Err: err}
	}
	outcome.Candidate = started

	if err := d.Process.WriteConfig(p); err != nil {
		return outcome, OperationalError(CodeStartFailed,
			"Whistle startup config could not be written",
			protocol.Object{"stage": StageSpawn, "reasonCode": "CONFIG_WRITE_FAILED"})
	}
	spawnResult, spawnErr := d.Process.Start(ctx, p)
	if spawnErr != nil {
		if ctx.Err() != nil {
			return outcome, ContextError(ctx)
		}
		return outcome, OperationalError(CodeStartFailed,
			"Whistle start command could not be executed",
			protocol.Object{"stage": StageSpawn, "reasonCode": "START_COMMAND_FAILED"})
	}
	if spawnResult.TimedOut {
		return outcome, OperationalError(CodeStartTimeout,
			"Whistle start command exceeded the startup deadline",
			protocol.Object{"stage": StageSpawn})
	}
	if spawnResult.ExitCode != 0 {
		return outcome, OperationalError(CodeStartFailed,
			"Whistle start command failed",
			protocol.Object{"stage": StageSpawn, "exitCode": spawnResult.ExitCode})
	}

	client, clientErr := d.ControlClient(p.Port)
	if clientErr != nil {
		return outcome, OperationalError(CodeAPIIncompatible,
			"Local control client could not be created",
			protocol.Object{"stage": StageSpawn, "reasonCode": "CONTROL_CLIENT_FAILED"})
	}
	owned, failure := d.Process.AwaitPortOwnership(ctx, p, client)
	if failure != nil {
		if failure.Kind == proc.HandshakePortOccupied {
			// milestone 之前端口上的 listener 不是本次候选：交给调用方决定换端口还是报冲突。
			return outcome, &CollisionError{Reason: failure.Reason}
		}
		return outcome, HandshakeError(failure)
	}

	metadata, metadataErr := d.awaitMetadata(ctx, p, options.Deadline)
	if metadataErr != nil {
		return outcome, metadataErr
	}
	// 端口归属与 metadata 都已证明，但出生身份还要再观察一次：平台命令（sysctl/ps、boot_id/stat）
	// 的暂时失败经公共有界重读后再判定，不能等同于“该进程身份不可用”，否则一次抖动就会让整次创建回滚。
	processStartID, birthErr := d.observeBirthIdentity(ctx, owned.Server.PID, options.Deadline)
	if birthErr != nil {
		return outcome, birthErr
	}
	apiPID := owned.Server.PID
	observed := &session.CandidateAttempt{
		Stage:          session.CandidateStageSpawnObserved,
		Plan:           planned.Plan,
		PreparedAt:     planned.PreparedAt,
		SpawnedAt:      &spawnedAt,
		Metadata:       StartingMetadataFromPlan(metadata),
		APIPID:         &apiPID,
		ProcessStartID: &processStartID,
	}
	if err := options.Persist(session.CandidateStageSpawnObserved, observed); err != nil {
		return outcome, &LocalError{Err: err}
	}
	outcome.Candidate = observed

	observation, preflightFailure := d.Process.Preflight(ctx, p, client, owned)
	if preflightFailure != nil {
		return outcome, HandshakeError(preflightFailure)
	}
	preflight, preflightErr := d.VerifiedPreflight(observation, metadata, processStartID)
	if preflightErr != nil {
		return outcome, preflightErr
	}
	checkpoint := &session.CandidateAttempt{
		Stage:      session.CandidateStagePreflight,
		Plan:       planned.Plan,
		PreparedAt: planned.PreparedAt,
		SpawnedAt:  &spawnedAt,
		Preflight:  preflight,
	}
	if err := options.Persist(session.CandidateStagePreflight, checkpoint); err != nil {
		return outcome, &LocalError{Err: err}
	}
	outcome.Candidate = checkpoint

	// generated config 含 identity nonce，running 之后不再需要；删除失败只作为 warning，
	// 不能因为临时文件把已经验证通过的实例伪装成失败。
	removal := proc.RemoveOwnedFile(p.ConfigPath)
	outcome.ConfigRetained = removal.Status != proc.RemovalRemoved && removal.Status != proc.RemovalAbsent
	return outcome, nil
}

// VerifiedPreflight 把握手证据归一化成可持久化的 VerifiedPreflight。
func (d Deps) VerifiedPreflight(
	observation proc.HandshakeObservation,
	metadata plan.StartingMetadata,
	processStartID string,
) (*session.VerifiedPreflight, error) {
	if len(observation.Capabilities.Plugins) > session.MaxPluginInventory {
		return nil, OperationalError(CodeCapabilityUnavailable,
			"Whistle plugin registry exceeds the supported inventory size",
			protocol.Object{"stage": StagePreflight, "reasonCode": "PLUGIN_INVENTORY_EXCEEDED"})
	}
	discovered := make([]session.DiscoveredPlugin, 0, len(observation.Capabilities.Plugins))
	for _, entry := range observation.Capabilities.Plugins {
		discovered = append(discovered, session.DiscoveredPlugin{
			Name:       entry.Protocol,
			ModuleName: entry.ModuleName,
			Version:    entry.Version,
			Path:       entry.Path,
			Disabled:   observation.Capabilities.DisabledAllPlugins || observation.Capabilities.DisabledPlugins[entry.Protocol],
		})
	}
	disabled := make(map[string]bool, len(observation.Capabilities.DisabledPlugins))
	for name, value := range observation.Capabilities.DisabledPlugins {
		disabled[name] = value
	}
	return &session.VerifiedPreflight{
		Version:         observation.Server.Version,
		APIPID:          observation.Server.PID,
		ProcessStartID:  processStartID,
		Metadata:        *StartingMetadataFromPlan(metadata),
		Discovered:      discovered,
		DisabledPlugins: disabled,
		ObservedAt:      d.Now(),
	}, nil
}

// observeBirthIdentity 读取刚启动进程的出生身份，并复用 process 的暂时失败有界重读。
//
// 结果是三类稳定错误，调用方按 candidate 失败回滚：
//   - live 且 token scheme 已知：返回 token；
//   - timeout/io-failed unknown：在启动 deadline 内最多观察 3 次，全部仍 unknown 才返回
//     SESSION_PROCESS_IDENTITY_UNAVAILABLE，details 带 status/reasonCode/attempts。deadline 先到
//     时立即停止重试并按同一种 unknown 上报（真正的“等不到 ready”由 awaitMetadata/握手报告，
//     这里已经证明端口归属，只是身份暂时读不到）；
//   - missing：进程在端口归属证明之后退出，返回 WHISTLE_START_FAILED（不是身份不可用，Agent 应重试
//     整条命令而不是检查平台命令是否可用）。
//
// token scheme 未知不重试：它是实现或版本不一致的确定性事实，再观察一次也会得到同一形状。
func (d Deps) observeBirthIdentity(ctx context.Context, pid int, deadline time.Time) (string, error) {
	result := process.ObserveWithRetry(ctx, d.Identity, pid, process.RetryOptions{Now: d.Clock.Now, Wait: d.IdentityWait, Deadline: deadline})
	if ctx.Err() != nil {
		return "", ContextError(ctx)
	}
	switch result.Status {
	case process.StatusLive:
		if process.ParseProcessStartID(result.ProcessStartID).Status != process.TokenKnown {
			return "", OperationalError(CodeProcessIdentityUnavailable,
				"Managed Whistle process birth identity scheme is not supported",
				protocol.Object{"stage": StageIdentity, "status": identityStatusUnknownScheme, "attempts": result.Attempts, "pid": pid})
		}
		return result.ProcessStartID, nil
	case process.StatusMissing:
		return "", OperationalError(CodeStartFailed,
			"Managed Whistle process exited before its birth identity could be recorded",
			protocol.Object{"stage": StageIdentity, "status": identityStatusMissing, "attempts": result.Attempts, "pid": pid})
	default:
		reason := result.Reason
		if reason == "" {
			reason = process.ReasonIOFailed
		}
		return "", OperationalError(CodeProcessIdentityUnavailable,
			"Managed Whistle process birth identity is unavailable",
			protocol.Object{"stage": StageIdentity, "status": identityStatusUnknown, "reasonCode": string(reason), "attempts": result.Attempts, "pid": pid})
	}
}

// awaitMetadata 在启动 deadline 内等待 canonical Starting metadata 出现并匹配计划。
//
// milestone 之后 metadata 通常已经写好；这里仍要有界轮询，因为 starting 先写 `_pid` 再补 `pid`，
// 不能把“暂时还没出现”当成身份失败，也不能用固定 sleep 冒充 ready 条件。
func (d Deps) awaitMetadata(ctx context.Context, p plan.Plan, deadline time.Time) (plan.StartingMetadata, error) {
	backoff := d.Limits.MetadataPollInterval
	for {
		metadata, present, err := d.Process.ReadStartingMetadata(p)
		if err != nil {
			return plan.StartingMetadata{}, OperationalError(CodeIdentityMismatch,
				"Starting metadata is unsafe or unreadable",
				protocol.Object{"stage": StageIdentity, "reasonCode": "METADATA_UNREADABLE"})
		}
		if present {
			if metadata.Main != p.ExpectedMain || metadata.Storage != p.Storage {
				return plan.StartingMetadata{}, OperationalError(CodeIdentityMismatch,
					"Starting metadata does not match the candidate plan",
					protocol.Object{"stage": StageIdentity, "reasonCode": "METADATA_MISMATCH"})
			}
			return metadata, nil
		}
		if d.Remaining(deadline) <= 0 {
			return plan.StartingMetadata{}, OperationalError(CodeStartTimeout,
				"Starting metadata did not appear before the startup deadline",
				protocol.Object{"stage": StageIdentity, "reasonCode": "METADATA_MISSING"})
		}
		if !Sleep(ctx, backoff) {
			return plan.StartingMetadata{}, ContextError(ctx)
		}
		if backoff < time.Second {
			backoff *= 2
			if backoff > time.Second {
				backoff = time.Second
			}
		}
	}
}

// IsCancelled 判断错误是否表示当前命令被取消。
func IsCancelled(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	var pe *protocol.Error
	return errors.As(err, &pe) && pe.Code == CodeCancelled
}
