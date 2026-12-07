package session

import "reflect"

// ValidateTransition 校验 previous → next 是否是允许的 lifecycle 迁移。
//
// previous 为 nil 表示首次创建。它是纯函数：只读取两个已解析状态，不访问文件系统、时钟或进程；
// 调用方负责在持锁状态下把校验结果用于 CAS 写入。
//
// 校验范围：
//   - revision 必须恰为旧值 + 1，`id/name/kind/creationOperationId/launchIntent/createdAt` 不可变；
//   - status 迁移必须在封闭白名单内（needs-recovery 还要看 origin）；
//   - attachment 超过正常上限时只允许单调减少；
//   - 同一 lifecycle 阶段内的 ownership 证据不得被替换（见 validateEvidence）。
//
// 返回的错误码是 `SESSION_STATE_TRANSITION_INVALID`；next 自身 schema 非法时优先返回 schema 错误。
func ValidateTransition(previous, next State) error {
	if next == nil {
		return transitionInvalidError("next-state-missing")
	}
	if err := ValidateState(next); err != nil {
		return err
	}
	if previous == nil {
		return validateInitialState(next)
	}
	if err := ValidateState(previous); err != nil {
		return err
	}
	prevMeta, nextMeta := previous.Identity(), next.Identity()

	switch {
	case prevMeta.SchemaVersion != nextMeta.SchemaVersion:
		return transitionInvalidError("schema-version-changed")
	case prevMeta.ID != nextMeta.ID:
		return transitionInvalidError("id-changed")
	case prevMeta.Name != nextMeta.Name:
		return transitionInvalidError("name-changed")
	case prevMeta.Kind != nextMeta.Kind:
		return transitionInvalidError("kind-changed")
	case prevMeta.CreationOperationID != nextMeta.CreationOperationID:
		return transitionInvalidError("creation-operation-changed")
	case prevMeta.CreatedAt != nextMeta.CreatedAt:
		return transitionInvalidError("created-at-changed")
	case !reflect.DeepEqual(prevMeta.Profiles, nextMeta.Profiles):
		return transitionInvalidError("profiles-changed")
	case !reflect.DeepEqual(prevMeta.LaunchIntent, nextMeta.LaunchIntent):
		return transitionInvalidError("launch-intent-changed")
	case nextMeta.Revision != prevMeta.Revision+1:
		return transitionInvalidError("revision-mismatch")
	case nextMeta.UpdatedAt < prevMeta.UpdatedAt:
		return transitionInvalidError("updated-at-regressed")
	case len(nextMeta.Attachments) > MaxAttachments && len(nextMeta.Attachments) >= len(prevMeta.Attachments):
		// 超过正常上限只可能是恢复路径；此状态下 attachment 只能被删除，不能继续增长。
		return transitionInvalidError("attachment-cap-exceeded")
	}
	if !lifecycleAllowed(previous, next) {
		return transitionInvalidError("lifecycle-transition")
	}
	return validateEvidence(previous, next)
}

// validateInitialState 校验首次创建。
//
// 唯一合法的初始状态是 revision 1 的 reserved creating：还没有 storage/port/candidate，attachment 为空。
func validateInitialState(next State) error {
	creating, ok := next.(*CreatingState)
	if !ok {
		return transitionInvalidError("initial-state-not-creating")
	}
	switch {
	case creating.Stage != StageReserved:
		return transitionInvalidError("initial-stage-not-reserved")
	case creating.Candidate != nil:
		return transitionInvalidError("initial-candidate-present")
	case creating.Revision != 1:
		return transitionInvalidError("initial-revision-not-one")
	case len(creating.Attachments) != 0:
		return transitionInvalidError("initial-attachments-not-empty")
	case creating.CreationOperationID != creating.Operation.OperationID:
		return transitionInvalidError("initial-operation-mismatch")
	}
	return nil
}

// lifecycleAllowed 判断 status 迁移是否在封闭白名单内。
func lifecycleAllowed(previous, next State) bool {
	switch previous.Lifecycle() {
	case StatusCreating:
		return statusIn(next.Lifecycle(), StatusCreating, StatusRunning, StatusNeedsRecovery, StatusKilling)
	case StatusStarting:
		return statusIn(next.Lifecycle(), StatusStarting, StatusRunning, StatusStopped, StatusNeedsRecovery, StatusKilling)
	case StatusRunning:
		return statusIn(next.Lifecycle(), StatusRunning, StatusStopping, StatusKilling)
	case StatusStopping:
		return statusIn(next.Lifecycle(), StatusStopping, StatusStopped, StatusNeedsRecovery, StatusKilling)
	case StatusStopped:
		return statusIn(next.Lifecycle(), StatusStopped, StatusStarting, StatusKilling)
	case StatusNeedsRecovery:
		if statusIn(next.Lifecycle(), StatusNeedsRecovery, StatusCreating, StatusStarting, StatusRunning, StatusStopped, StatusKilling) {
			return true
		}
		// stop recovery 必须先回到自己的 checkpoint 机器，不能直接发布 stopped。
		if _, stopOrigin := previous.(*RecoveringStopState); stopOrigin {
			return next.Lifecycle() == StatusStopping
		}
		return false
	case StatusKilling:
		return next.Lifecycle() == StatusKilling
	default:
		return false
	}
}

// statusIn 判断 status 是否属于给定集合。
func statusIn(status Status, allowed ...Status) bool {
	for _, candidate := range allowed {
		if candidate == status {
			return true
		}
	}
	return false
}

// validateEvidence 校验同一 lifecycle 关系内的 ownership 证据稳定性。
//
// 只覆盖本包能够在没有 Whistle 的情况下证明的部分：storage/run 快照不可被替换、stop 目标必须来自
// 已发布的运行身份、停止检查点只能追加、stopped 证据必须与目标 run 一致。跨阶段的 Whistle 效果
// 验证由后续 session 命令在发布 running/stopped 之前完成。
func validateEvidence(previous, next State) error {
	switch prev := previous.(type) {
	case *CreatingState:
		switch typed := next.(type) {
		case *CreatingState:
			return validateCreatingEvidence(prev, typed)
		case *RunningState:
			// creating → running 必须由当前 candidate 的已验证 preflight 投影而来：同一 incarnation、
			// 同一 operation、同一 storage，且 API PID/birth token/版本/metadata/端口/startedAt 都来自该
			// candidate 的 VerifiedPreflight（与 starting → running 同一条规则）。
			if prev.Candidate == nil {
				return transitionInvalidError("running-without-candidate")
			}
			return validateRunMatchesCandidate(typed.CurrentRun, *prev.Candidate,
				prev.Operation.IncarnationID, prev.Operation.OperationID,
				ManagedStorageFromPlan(prev.Candidate.Plan))
		}
		return nil
	case *StartingState:
		if starting, ok := next.(*StartingState); ok {
			return validateStartingEvidence(prev, starting)
		}
		switch typed := next.(type) {
		case *RunningState:
			return validateRunMatchesCandidate(
				typed.CurrentRun, prev.Candidate, prev.Operation.IncarnationID, prev.Operation.OperationID, prev.Storage)
		case *StoppedState:
			return validateStoppedMatchesStartup(typed, prev)
		}
		return nil
	case *RunningState:
		switch typed := next.(type) {
		case *RunningState:
			if typed.Storage != prev.Storage {
				return transitionInvalidError("running-storage-changed")
			}
			if !reflect.DeepEqual(typed.CurrentRun, prev.CurrentRun) {
				return transitionInvalidError("running-identity-changed")
			}
			return nil
		case *StoppingState:
			if prev.ActiveRound != nil {
				// stopping 不携带 Round 指针：带着 open Round 进入 stop 会让指针被静默丢弃，Round 再也
				// 无法收敛。产品语义是先 `record stop`/`record abort`，再由 stop 写 stopping。
				return transitionInvalidError("stop-with-active-round")
			}
			if typed.Storage != prev.Storage {
				return transitionInvalidError("stop-storage-mismatch")
			}
			if !reflect.DeepEqual(typed.Operation.TargetRun, prev.CurrentRun) {
				return transitionInvalidError("stop-target-mismatch")
			}
			return nil
		}
		return nil
	case *StoppingState:
		switch typed := next.(type) {
		case *StoppingState:
			return validateSameStopTarget(prev.Operation, typed.Operation)
		case *RecoveringStopState:
			return validateSameStopTarget(prev.Operation, typed.Operation)
		case *StoppedState:
			return validateStoppedMatchesRun(typed, prev.Storage, prev.Operation.TargetRun, prev.UpdatedAt)
		}
		return nil
	case *RecoveringStopState:
		switch typed := next.(type) {
		case *StoppingState:
			return validateSameStopTarget(prev.Operation, typed.Operation)
		case *RecoveringStopState:
			return validateSameStopTarget(prev.Operation, typed.Operation)
		case *StoppedState:
			return validateStoppedMatchesRun(typed, prev.Storage, prev.Operation.TargetRun, prev.UpdatedAt)
		}
		return nil
	case *StoppedState:
		switch typed := next.(type) {
		case *StoppedState:
			if typed.Storage != prev.Storage {
				return transitionInvalidError("stopped-storage-changed")
			}
			if !reflect.DeepEqual(typed.LastRun, prev.LastRun) {
				return transitionInvalidError("stopped-last-run-changed")
			}
			if !reflect.DeepEqual(typed.Resources, prev.Resources) {
				return transitionInvalidError("stopped-resources-changed")
			}
			return nil
		case *StartingState:
			if typed.Storage != prev.Storage {
				return transitionInvalidError("restart-storage-changed")
			}
			if !reflect.DeepEqual(typed.LastRun, prev.LastRun) {
				return transitionInvalidError("restart-last-run-changed")
			}
			if ManagedStorageFromPlan(typed.Candidate.Plan) != prev.Storage {
				return transitionInvalidError("restart-candidate-storage-mismatch")
			}
			if typed.Operation.IncarnationID == prev.LastRun.IncarnationID {
				return transitionInvalidError("restart-incarnation-reused")
			}
			return nil
		}
		return nil
	case *KillingState:
		killing, ok := next.(*KillingState)
		if !ok {
			return nil
		}
		if killing.Operation.OperationID != prev.Operation.OperationID {
			return transitionInvalidError("kill-operation-changed")
		}
		if !reflect.DeepEqual(killing.Operation.Target, prev.Operation.Target) {
			return transitionInvalidError("kill-target-changed")
		}
		// Round 快照只能“保持不变”或“在被收敛为终态后清空”：commit 之后再凭空出现一个 pointer 会让
		// kill 声称 abort 了一个它从未 fence 过的 Round。
		switch {
		case prev.Operation.ActiveRound == nil:
			if killing.Operation.ActiveRound != nil {
				return transitionInvalidError("kill-active-round-fabricated")
			}
		case killing.Operation.ActiveRound != nil:
			if !reflect.DeepEqual(*killing.Operation.ActiveRound, *prev.Operation.ActiveRound) {
				return transitionInvalidError("kill-active-round-changed")
			}
		}
		return nil
	default:
		return nil
	}
}

// validateCreatingEvidence 校验创建阶段内部推进。
func validateCreatingEvidence(previous, next *CreatingState) error {
	if !reflect.DeepEqual(previous.Operation, next.Operation) {
		return transitionInvalidError("creating-operation-changed")
	}
	if previous.Candidate == nil {
		// reserved 之后第一次发布 candidate 是合法推进。
		return nil
	}
	if next.Candidate == nil {
		// 只有“已清理当前 candidate 并用有界摘要退休”这一条路径允许清空 candidate。
		if !isExactCandidateRetirement(previous, next) {
			return transitionInvalidError("creating-candidate-disappeared")
		}
		return nil
	}
	if !reflect.DeepEqual(previous.Candidate.Plan, next.Candidate.Plan) {
		return transitionInvalidError("creating-candidate-plan-changed")
	}
	if candidateStageRank(next.Candidate.Stage) < candidateStageRank(previous.Candidate.Stage) {
		return transitionInvalidError("creating-candidate-stage-regressed")
	}
	if previous.Candidate.SpawnedAt != nil && !reflect.DeepEqual(previous.Candidate.SpawnedAt, next.Candidate.SpawnedAt) {
		return transitionInvalidError("creating-candidate-spawn-evidence-changed")
	}
	if previous.Candidate.Preflight != nil && !reflect.DeepEqual(previous.Candidate.Preflight, next.Candidate.Preflight) {
		return transitionInvalidError("creating-candidate-preflight-changed")
	}
	return nil
}

// validateStartingEvidence 校验启动阶段内部推进。
func validateStartingEvidence(previous, next *StartingState) error {
	if previous.Storage != next.Storage {
		return transitionInvalidError("starting-storage-changed")
	}
	if !reflect.DeepEqual(previous.LastRun, next.LastRun) {
		return transitionInvalidError("starting-last-run-changed")
	}
	// operation.stage 会随 candidate 推进，所以只比较不可变的 operation 身份。
	if previous.Operation.Kind != next.Operation.Kind ||
		previous.Operation.OperationID != next.Operation.OperationID ||
		previous.Operation.IncarnationID != next.Operation.IncarnationID {
		return transitionInvalidError("starting-operation-changed")
	}
	if !reflect.DeepEqual(previous.Candidate.Plan, next.Candidate.Plan) {
		return transitionInvalidError("starting-candidate-plan-changed")
	}
	if candidateStageRank(next.Candidate.Stage) < candidateStageRank(previous.Candidate.Stage) {
		return transitionInvalidError("starting-candidate-stage-regressed")
	}
	if previous.Candidate.SpawnedAt != nil && !reflect.DeepEqual(previous.Candidate.SpawnedAt, next.Candidate.SpawnedAt) {
		return transitionInvalidError("starting-candidate-spawn-evidence-changed")
	}
	if previous.Candidate.Preflight != nil && !reflect.DeepEqual(previous.Candidate.Preflight, next.Candidate.Preflight) {
		return transitionInvalidError("starting-candidate-preflight-changed")
	}
	return nil
}

// isExactCandidateRetirement 判断 next 是否只是把当前 candidate 换成一条退休摘要。
//
// retiredCandidates 是有界历史（最多 MaxRetiredCandidates 条“最近退休”摘要），不是全量账本：
// 满额时最旧一条被丢弃，其余摘要必须逐字段保持不变，最后一条必须精确描述被清空的当前 candidate。
// 允许多次恢复后继续退休是必要的，否则更长的恢复序列会因“摘要数量超限”让合法的 create→create
// 收敛被拒绝，把创建永久卡在无法写回的状态上。
func isExactCandidateRetirement(previous, next *CreatingState) bool {
	if next.Stage != StageReserved {
		return false
	}
	expected := len(previous.RetiredCandidates) + 1
	if expected > MaxRetiredCandidates {
		expected = MaxRetiredCandidates
	}
	if len(next.RetiredCandidates) != expected {
		return false
	}
	history := previous.RetiredCandidates
	if len(history) > len(next.RetiredCandidates)-1 {
		// 满额时 next 的第一条对应 previous 的第二条（最旧摘要被丢弃）。
		history = history[len(history)-(len(next.RetiredCandidates)-1):]
	}
	if !reflect.DeepEqual(history, next.RetiredCandidates[:len(next.RetiredCandidates)-1]) {
		return false
	}
	retired := next.RetiredCandidates[len(next.RetiredCandidates)-1]
	plan := previous.Candidate.Plan
	return retired.CandidateID == plan.CandidateID &&
		retired.Index == plan.Index &&
		retired.Port == plan.Port &&
		retired.Storage == plan.Storage
}

// candidateStageRank 返回 candidate 阶段的单调序号。
func candidateStageRank(stage CandidateStage) int {
	switch stage {
	case CandidateStagePlanned:
		return 0
	case CandidateStageSpawnStarted:
		return 1
	case CandidateStageSpawnObserved:
		return 2
	case CandidateStagePreflight:
		return 3
	default:
		return -1
	}
}

// validateSameStopTarget 校验同一 stop 操作只能前进检查点。
func validateSameStopTarget(previous, next StopOperation) error {
	if previous.OperationID != next.OperationID {
		return transitionInvalidError("stop-operation-changed")
	}
	if !reflect.DeepEqual(previous.TargetRun, next.TargetRun) {
		return transitionInvalidError("stop-target-changed")
	}
	if len(next.Checkpoints) < len(previous.Checkpoints) {
		return transitionInvalidError("stop-checkpoint-removed")
	}
	for index := range previous.Checkpoints {
		if previous.Checkpoints[index] != next.Checkpoints[index] {
			return transitionInvalidError("stop-checkpoint-changed")
		}
	}
	return nil
}

// validateStoppedMatchesRun 校验 stopped 证据确实来自被停止的那次运行。
func validateStoppedMatchesRun(stopped *StoppedState, storage ManagedStorage, run CurrentRun, previousUpdatedAt string) error {
	if stopped.Storage != storage {
		return transitionInvalidError("stopped-storage-mismatch")
	}
	if stopped.LastRun.IncarnationID != run.IncarnationID ||
		stopped.LastRun.Storage != run.Storage.LogicalStorage ||
		stopped.LastRun.WhistleVersion != run.WhistleVersion ||
		stopped.LastRun.BindHost != run.Proxy.BindHost ||
		stopped.LastRun.Port != run.Proxy.Port ||
		stopped.LastRun.StartedAt != run.StartedAt ||
		!reflect.DeepEqual(stopped.LastRun.LanURLs, run.Proxy.LanURLs) {
		return transitionInvalidError("stopped-last-run-mismatch")
	}
	if stopped.LastRun.StoppedAt < previousUpdatedAt {
		return transitionInvalidError("stopped-before-stop-time")
	}
	if !reflect.DeepEqual(stopped.Resources, StoppedResourcesFromRun(run)) {
		return transitionInvalidError("stopped-resources-mismatch")
	}
	return nil
}

// validateStoppedMatchesStartup 校验启动失败后直接收敛为 stopped 时使用的证据。
func validateStoppedMatchesStartup(stopped *StoppedState, starting *StartingState) error {
	if stopped.Storage != starting.Storage {
		return transitionInvalidError("stopped-storage-mismatch")
	}
	if !reflect.DeepEqual(stopped.LastRun, starting.LastRun) {
		return transitionInvalidError("stopped-last-run-changed")
	}
	if !reflect.DeepEqual(stopped.Resources, StoppedResourcesFromPlan(starting.Operation.OperationID, starting.Candidate.Plan)) {
		return transitionInvalidError("stopped-resources-mismatch")
	}
	return nil
}

// validateRunMatchesCandidate 校验发布 running 时使用的身份确实来自已验证 candidate。
//
// 它只证明“状态内部自洽”（同一 incarnation、同一 candidate、同一 storage、同一 API 身份）；
// Whistle 的真实可达性与能力验证由启动命令在 preflight 中完成。
func validateRunMatchesCandidate(
	run CurrentRun, candidate CandidateAttempt, incarnationID, attemptID string, storage ManagedStorage,
) error {
	if candidate.Preflight == nil {
		return transitionInvalidError("running-without-preflight")
	}
	plan := candidate.Plan
	preflight := candidate.Preflight
	switch {
	case run.IncarnationID != incarnationID:
		return transitionInvalidError("running-incarnation-mismatch")
	case run.AttemptID != attemptID:
		return transitionInvalidError("running-attempt-mismatch")
	case run.CandidateID != plan.CandidateID:
		return transitionInvalidError("running-candidate-mismatch")
	case run.IdentityNonce != plan.IdentityNonce:
		return transitionInvalidError("running-nonce-mismatch")
	case run.Storage != storage:
		return transitionInvalidError("running-storage-mismatch")
	case run.APIPID != preflight.APIPID:
		return transitionInvalidError("running-api-pid-mismatch")
	case run.ProcessStartID != preflight.ProcessStartID:
		return transitionInvalidError("running-process-identity-mismatch")
	case run.WhistleVersion != preflight.Version:
		return transitionInvalidError("running-version-mismatch")
	case !reflect.DeepEqual(run.Metadata, preflight.Metadata):
		return transitionInvalidError("running-metadata-mismatch")
	case run.Proxy.Port != plan.Port:
		return transitionInvalidError("running-port-mismatch")
	case run.StartedAt != preflight.ObservedAt:
		return transitionInvalidError("running-started-at-mismatch")
	}
	return nil
}
