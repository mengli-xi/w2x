package session

import (
	"strings"
	"testing"
	"time"
)

// asNext 把 next 调整成“紧接 previous 的下一版”：revision +1，updatedAt 前进一分钟。
//
// 其它身份字段必须保持一致，因此测试只表达“我在验证哪一处不变量”。
func asNext(previous, next State) {
	meta := next.Identity()
	meta.Revision = previous.Identity().Revision + 1
	meta.UpdatedAt = fixtureLater
}

// requireTransitionOK 断言迁移合法。
func requireTransitionOK(t *testing.T, previous, next State) {
	t.Helper()
	if err := ValidateTransition(previous, next); err != nil {
		t.Fatalf("ValidateTransition rejected a valid transition: %v", err)
	}
}

// requireTransitionInvalid 断言迁移被拒绝且返回稳定错误码。
func requireTransitionInvalid(t *testing.T, previous, next State, code string) {
	t.Helper()
	requireProtocolError(t, ValidateTransition(previous, next), code)
}

// TestTransitionInitialState 校验首次创建只接受 reserved creating。
func TestTransitionInitialState(t *testing.T) {
	requireTransitionOK(t, nil, fixtureCreatingState(nil))

	revisionTwo := fixtureCreatingState(nil)
	revisionTwo.Revision = 2
	requireTransitionInvalid(t, nil, revisionTwo, CodeStateTransitionInvalid)

	planned := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
	requireTransitionInvalid(t, nil, planned, CodeStateTransitionInvalid)

	withAttachment := fixtureCreatingState(nil)
	withAttachment.Attachments = []Attachment{{
		BindingID: fixtureBindingID, WorkspacePath: "/Users/tester/project", WorkspaceHash: fixtureDigest(), AttachedAt: fixtureNow,
	}}
	requireTransitionInvalid(t, nil, withAttachment, CodeStateTransitionInvalid)

	requireTransitionInvalid(t, nil, fixtureRunningState(), CodeStateTransitionInvalid)
	requireTransitionInvalid(t, nil, nil, CodeStateTransitionInvalid)
}

// TestTransitionAllowedLifecycle 覆盖白名单内的迁移。
func TestTransitionAllowedLifecycle(t *testing.T) {
	t.Run("creating-to-planned", func(t *testing.T) {
		previous := fixtureCreatingState(nil)
		next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("creating-to-running", func(t *testing.T) {
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePreflight)))
		previous.Stage = StagePublishingRunning
		previous.Revision = 5
		running := fixtureRunningState()
		asNext(previous, running)
		requireTransitionOK(t, previous, running)
	})
	t.Run("starting-to-running", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStagePreflight)
		running := fixtureRunningStateFor(fixtureNextIncarnationID, fixtureStartOperationID)
		asNext(previous, running)
		requireTransitionOK(t, previous, running)
	})
	t.Run("running-to-running", func(t *testing.T) {
		previous := fixtureRunningState()
		next := fixtureRunningState()
		next.Attachments = []Attachment{{
			BindingID: fixtureBindingID, WorkspacePath: "/Users/tester/project", WorkspaceHash: fixtureDigest(), AttachedAt: fixtureLater,
		}}
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("running-to-stopping", func(t *testing.T) {
		previous := fixtureRunningState()
		next := fixtureStoppingState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("starting-to-stopped", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnStarted)
		next := fixtureStoppedState()
		next.Storage = previous.Storage
		next.LastRun = previous.LastRun
		next.Resources = StoppedResourcesFromPlan(previous.Operation.OperationID, previous.Candidate.Plan)
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("starting-to-running-stage-progress", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnObserved)
		next := fixtureStartingState(CandidateStagePreflight)
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("stopping-to-stopping", func(t *testing.T) {
		previous := fixtureStoppingState()
		next := fixtureStoppingState()
		next.Operation.Checkpoints = []StoppingStage{StopProofVerified, StopProcessGone}
		next.Operation.Stage = StopProcessGone
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("stopping-to-stopped", func(t *testing.T) {
		previous := fixtureStoppingState()
		next := fixtureStoppedState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("stopping-to-recovery", func(t *testing.T) {
		previous := fixtureStoppingState()
		next := fixtureRecoveringStopState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("recovery-stop-to-stopping", func(t *testing.T) {
		previous := fixtureRecoveringStopState()
		next := fixtureStoppingState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("recovery-stop-to-stopped", func(t *testing.T) {
		previous := fixtureRecoveringStopState()
		next := fixtureStoppedState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("stopped-to-stopped", func(t *testing.T) {
		previous := fixtureStoppedState()
		next := fixtureStoppedState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("stopped-to-starting", func(t *testing.T) {
		previous := fixtureStoppedState()
		next := fixtureStartingState(CandidateStagePlanned)
		next.Candidate = fixtureCandidate(CandidateStagePlanned)
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("running-to-killing", func(t *testing.T) {
		previous := fixtureRunningState()
		next := fixtureKillingState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("killing-to-killing", func(t *testing.T) {
		previous := fixtureKillingState()
		next := fixtureKillingState()
		next.Operation.Stage = KillCleaning
		next.Operation.Resources.Process = KillResourceDeleted
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("recovery-new-to-creating", func(t *testing.T) {
		previous := fixtureRecoveringNewState(nil)
		next := fixtureCreatingState(nil)
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
}

// TestTransitionActiveRoundRules 校验 open Round 指针在同阶段迁移里的约束。
//
// 规则来自 session-command-group §6：`stop` 只能在 activeRound 为 null 时发布 stopping；kill 的
// commit 会把正在进行的 Round 一并 fence 成 aborting，之后只能把它清空（终态已收敛），不能改写或
// 凭空新增。
func TestTransitionActiveRoundRules(t *testing.T) {
	t.Run("running-round-phases-progress", func(t *testing.T) {
		previous := fixtureRunningState()
		for _, phase := range []RoundPhase{RoundPhaseRegistering, RoundPhaseActive, RoundPhaseCompleting, RoundPhaseAborting} {
			next := fixtureRunningStateWithRound(phase)
			asNext(previous, next)
			requireTransitionOK(t, previous, next)
			previous = next
		}
	})
	t.Run("running-round-cleared", func(t *testing.T) {
		previous := fixtureRunningStateWithRound(RoundPhaseCompleting)
		next := fixtureRunningState()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("running-with-round-to-stopping", func(t *testing.T) {
		previous := fixtureRunningStateWithRound(RoundPhaseActive)
		next := fixtureStoppingState()
		asNext(previous, next)
		err := requireProtocolError(t, ValidateTransition(previous, next), CodeStateTransitionInvalid)
		if got, _ := err.Details["reason"].(string); got != "stop-with-active-round" {
			t.Fatalf("reason = %q, want stop-with-active-round", got)
		}
	})
	t.Run("running-to-killing-aborts-round", func(t *testing.T) {
		previous := fixtureRunningStateWithRound(RoundPhaseActive)
		next := fixtureKillingStateWithRound()
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("killing-round-cleared", func(t *testing.T) {
		previous := fixtureKillingStateWithRound()
		next := fixtureKillingState()
		next.Operation.Stage = KillCleaning
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("killing-round-fabricated", func(t *testing.T) {
		previous := fixtureKillingState()
		next := fixtureKillingStateWithRound()
		asNext(previous, next)
		err := requireProtocolError(t, ValidateTransition(previous, next), CodeStateTransitionInvalid)
		if got, _ := err.Details["reason"].(string); got != "kill-active-round-fabricated" {
			t.Fatalf("reason = %q, want kill-active-round-fabricated", got)
		}
	})
	t.Run("killing-round-changed", func(t *testing.T) {
		previous := fixtureKillingStateWithRound()
		next := fixtureKillingStateWithRound()
		next.Operation.ActiveRound.RoundID = fixtureOtherSessionID
		asNext(previous, next)
		err := requireProtocolError(t, ValidateTransition(previous, next), CodeStateTransitionInvalid)
		if got, _ := err.Details["reason"].(string); got != "kill-active-round-changed" {
			t.Fatalf("reason = %q, want kill-active-round-changed", got)
		}
	})
	t.Run("stopped-with-round-rejected", func(t *testing.T) {
		previous := fixtureStoppingState()
		next := fixtureStoppedState()
		next.ActiveRound = fixtureActiveRound(RoundPhaseActive)
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateSchemaInvalid)
	})
}

// TestTransitionRejectsDisallowedLifecycle 覆盖白名单外的迁移。
func TestTransitionRejectsDisallowedLifecycle(t *testing.T) {
	cases := []struct {
		name     string
		previous State
		next     State
	}{
		{name: "running-to-stopped", previous: fixtureRunningState(), next: fixtureStoppedState()},
		{name: "running-to-starting", previous: fixtureRunningState(), next: fixtureStartingState(CandidateStagePlanned)},
		{name: "stopped-to-running", previous: fixtureStoppedState(), next: fixtureRunningState()},
		{name: "stopped-to-stopping", previous: fixtureStoppedState(), next: fixtureStoppingState()},
		{name: "killing-to-stopped", previous: fixtureKillingState(), next: fixtureStoppedState()},
		{name: "creating-to-stopped", previous: fixtureCreatingState(nil), next: fixtureStoppedState()},
		{name: "recovery-new-to-stopping", previous: fixtureRecoveringNewState(nil), next: fixtureStoppingState()},
		{name: "recovery-start-to-stopping", previous: fixtureRecoveringStartState(), next: fixtureStoppingState()},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			asNext(test.previous, test.next)
			requireTransitionInvalid(t, test.previous, test.next, CodeStateTransitionInvalid)
		})
	}
}

// TestTransitionRejectsIdentityChanges 校验 identity 与 revision 不变量。
func TestTransitionRejectsIdentityChanges(t *testing.T) {
	cases := map[string]func(State){
		"id":   func(next State) { next.Identity().ID = fixtureOtherSessionID },
		"name": func(next State) { next.Identity().Name = "other-session" },

		"creation-operation": func(next State) { next.Identity().CreationOperationID = fixtureStopOperationID },
		"created-at":         func(next State) { next.Identity().CreatedAt = fixtureLater },
		"launch-intent": func(next State) {
			next.Identity().LaunchIntent.RequestCache.Size = MaxRequestCacheSize
		},
		"revision-skip":   func(next State) { next.Identity().Revision += 2 },
		"revision-same":   func(next State) { next.Identity().Revision -= 1 },
		"updated-at-back": func(next State) { next.Identity().UpdatedAt = fixtureNow },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			previous := fixtureRunningState()
			// 让 previous.updatedAt 晚于 createdAt，才能区分“时间回退”与 schema 的 createdAt 下界。
			previous.UpdatedAt = FormatTimestamp(fixtureTime.Add(30 * time.Second))
			next := fixtureRunningState()
			asNext(previous, next)
			mutate(next)
			requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
		})
	}
}

// TestTransitionRejectsAttachmentCapGrowth 校验超过正常上限后 attachment 只能减少。
func TestTransitionRejectsAttachmentCapGrowth(t *testing.T) {
	build := func(count int) []Attachment {
		entries := make([]Attachment, count)
		for index := range entries {
			entries[index] = Attachment{
				BindingID:     fixtureUUID(index + 1),
				WorkspacePath: "/Users/tester/project",
				WorkspaceHash: fixtureDigestAt(index + 1),
				AttachedAt:    fixtureNow,
			}
		}
		return entries
	}

	previous := fixtureRunningState()
	previous.Attachments = build(MaxRecoveryAttachments)
	previous.Revision = 20
	growing := fixtureRunningState()
	growing.Attachments = build(MaxRecoveryAttachments)
	asNext(previous, growing)
	requireTransitionInvalid(t, previous, growing, CodeStateTransitionInvalid)

	shrinking := fixtureRunningState()
	shrinking.Attachments = build(MaxRecoveryAttachments - 1)
	asNext(previous, shrinking)
	requireTransitionOK(t, previous, shrinking)
}

// TestTransitionStartingEvidence 校验启动阶段内部推进与失败收敛。
func TestTransitionStartingEvidence(t *testing.T) {
	t.Run("stage-regressed", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnObserved)
		next := fixtureStartingState(CandidateStageSpawnStarted)
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("plan-changed", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnStarted)
		next := fixtureStartingState(CandidateStageSpawnStarted)
		next.Candidate.Plan.Port = 9000
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("last-run-changed", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnStarted)
		next := fixtureStartingState(CandidateStageSpawnStarted)
		next.LastRun.Port = 9000
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("operation-changed", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnStarted)
		next := fixtureStartingState(CandidateStageSpawnStarted)
		next.Operation.OperationID = fixtureStopOperationID
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("stopped-resources-mismatch", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnStarted)
		next := fixtureStoppedState()
		next.Storage = previous.Storage
		next.LastRun = previous.LastRun
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("running-without-preflight", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStageSpawnObserved)
		running := fixtureRunningStateFor(fixtureNextIncarnationID, fixtureStartOperationID)
		asNext(previous, running)
		requireTransitionInvalid(t, previous, running, CodeStateTransitionInvalid)
	})
	t.Run("running-nonce-mismatch", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStagePreflight)
		running := fixtureRunningStateFor(fixtureNextIncarnationID, fixtureStartOperationID)
		running.CurrentRun.IdentityNonce = "30000000-0000-4000-8000-000000000009"
		asNext(previous, running)
		requireTransitionInvalid(t, previous, running, CodeStateTransitionInvalid)
	})
	t.Run("running-attempt-mismatch", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStagePreflight)
		running := fixtureRunningStateFor(fixtureNextIncarnationID, fixtureOperationID)
		asNext(previous, running)
		requireTransitionInvalid(t, previous, running, CodeStateTransitionInvalid)
	})
	t.Run("running-port-mismatch", func(t *testing.T) {
		previous := fixtureStartingState(CandidateStagePreflight)
		running := fixtureRunningStateFor(fixtureNextIncarnationID, fixtureStartOperationID)
		running.CurrentRun.Proxy.Port = 9000
		asNext(previous, running)
		requireTransitionInvalid(t, previous, running, CodeStateTransitionInvalid)
	})
}

// TestTransitionRejectsOwnershipDrift 校验同一阶段内所有权证据不可替换。
func TestTransitionRejectsOwnershipDrift(t *testing.T) {
	t.Run("running-identity", func(t *testing.T) {
		previous := fixtureRunningState()
		next := fixtureRunningState()
		next.CurrentRun.IdentityNonce = "30000000-0000-4000-8000-000000000009"
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("running-storage", func(t *testing.T) {
		previous := fixtureRunningState()
		next := fixtureRunningState()
		next.Storage.StorageDir = "/Users/tester/other"
		next.CurrentRun.Storage.StorageDir = "/Users/tester/other"
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("stop-target", func(t *testing.T) {
		previous := fixtureRunningState()
		next := fixtureStoppingState()
		next.Operation.TargetRun.Proxy.Port = 9000
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("checkpoint-removed", func(t *testing.T) {
		previous := fixtureStoppingState()
		previous.Operation.Checkpoints = []StoppingStage{StopProofVerified, StopProcessGone}
		previous.Operation.Stage = StopProcessGone
		next := fixtureStoppingState()
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("checkpoint-reordered", func(t *testing.T) {
		previous := fixtureStoppingState()
		previous.Operation.Checkpoints = []StoppingStage{StopProofVerified, StopSidecarsStopped}
		previous.Operation.Stage = StopSidecarsStopped
		next := fixtureStoppingState()
		next.Operation.Checkpoints = []StoppingStage{StopProofVerified, StopArtifactsCleaned}
		next.Operation.Stage = StopArtifactsCleaned
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("stopped-last-run", func(t *testing.T) {
		previous := fixtureStoppedState()
		next := fixtureStoppedState()
		next.LastRun.Port = 9000
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("stopped-resources", func(t *testing.T) {
		previous := fixtureStoppedState()
		next := fixtureStoppedState()
		next.Resources.MetadataFile = "/Users/tester/other.json"
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("restart-incarnation-reused", func(t *testing.T) {
		previous := fixtureStoppedState()
		next := fixtureStartingState(CandidateStagePlanned)
		next.Candidate = fixtureCandidate(CandidateStagePlanned)
		next.Operation.IncarnationID = previous.LastRun.IncarnationID
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("restart-storage", func(t *testing.T) {
		previous := fixtureStoppedState()
		next := fixtureStartingState(CandidateStagePlanned)
		next.Candidate = fixtureCandidate(CandidateStagePlanned)
		next.Storage.StorageDir = "/Users/tester/other"
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("kill-target", func(t *testing.T) {
		previous := fixtureKillingState()
		next := fixtureKillingState()
		next.Operation.Target.Run.APIPID = 9999
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("kill-operation", func(t *testing.T) {
		previous := fixtureKillingState()
		next := fixtureKillingState()
		next.Operation.OperationID = fixtureStopOperationID
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
}

// TestTransitionCreatingCandidateRules 校验创建阶段 candidate 推进规则。
func TestTransitionCreatingCandidateRules(t *testing.T) {
	t.Run("plan-changed", func(t *testing.T) {
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
		next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
		next.Candidate.Plan.Port = 9000
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("stage-regressed", func(t *testing.T) {
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnObserved)))
		next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnStarted)))
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("candidate-disappeared", func(t *testing.T) {
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
		next := fixtureCreatingState(nil)
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("exact-retirement", func(t *testing.T) {
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnStarted)))
		plan := previous.Candidate.Plan
		next := fixtureCreatingState(nil)
		next.RetiredCandidates = []RetiredCandidate{{
			CandidateID: plan.CandidateID,
			Index:       plan.Index,
			Port:        plan.Port,
			Storage:     plan.Storage,
			ReasonCode:  "RECOVERED_STALE_CANDIDATE",
			RetiredAt:   fixtureLater,
		}}
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("bounded-retirement-history", func(t *testing.T) {
		// 有界历史满额后仍允许继续退休：丢弃最旧摘要，其余逐字段保持，最后一条描述当前 candidate。
		history := make([]RetiredCandidate, MaxRetiredCandidates)
		for index := range history {
			history[index] = RetiredCandidate{
				CandidateID: "candidate-history-" + strconvItoaPadded(index),
				Index:       index,
				Port:        9000 + index,
				Storage:     fixtureStorage().LogicalStorage,
				ReasonCode:  "port-collision",
				RetiredAt:   fixtureNow,
			}
		}
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnStarted)))
		previous.RetiredCandidates = history
		plan := previous.Candidate.Plan
		next := fixtureCreatingState(nil)
		next.RetiredCandidates = append(append([]RetiredCandidate(nil), history[1:]...), RetiredCandidate{
			CandidateID: plan.CandidateID,
			Index:       plan.Index,
			Port:        plan.Port,
			Storage:     plan.Storage,
			ReasonCode:  "stale-attempt-cleaned",
			RetiredAt:   fixtureLater,
		})
		asNext(previous, next)
		requireTransitionOK(t, previous, next)
	})
	t.Run("bounded-retirement-history-drops-newest", func(t *testing.T) {
		// 丢弃最旧一条之外的任何位置变化都必须拒绝，避免自由改写历史。
		history := make([]RetiredCandidate, MaxRetiredCandidates)
		for index := range history {
			history[index] = RetiredCandidate{
				CandidateID: "candidate-history-" + strconvItoaPadded(index),
				Index:       index,
				Port:        9000 + index,
				Storage:     fixtureStorage().LogicalStorage,
				ReasonCode:  "port-collision",
				RetiredAt:   fixtureNow,
			}
		}
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnStarted)))
		previous.RetiredCandidates = history
		plan := previous.Candidate.Plan
		next := fixtureCreatingState(nil)
		next.RetiredCandidates = append(append([]RetiredCandidate(nil), history[:len(history)-1]...), RetiredCandidate{
			CandidateID: plan.CandidateID,
			Index:       plan.Index,
			Port:        plan.Port,
			Storage:     plan.Storage,
			ReasonCode:  "stale-attempt-cleaned",
			RetiredAt:   fixtureLater,
		})
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("retirement-without-matching-summary", func(t *testing.T) {
		previous := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnStarted)))
		next := fixtureCreatingState(nil)
		next.RetiredCandidates = []RetiredCandidate{{
			CandidateID: "candidate-2",
			Index:       1,
			Port:        9000,
			Storage:     fixtureStorage().LogicalStorage,
			ReasonCode:  "RECOVERED_STALE_CANDIDATE",
			RetiredAt:   fixtureLater,
		}}
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
}

// TestTransitionCreatingToRunningRequiresPreflightEvidence 校验 creating→running 必须带 preflight 证据。
//
// 与 starting→running 同一条规则：running 的 currentRun 必须能由同一 candidate 的已验证
// VerifiedPreflight 投影出来，不能凭空发布一个没有观察证据的运行身份。
func TestTransitionCreatingToRunningRequiresPreflightEvidence(t *testing.T) {
	runningFrom := func(previous *CreatingState, candidate CandidateAttempt) *RunningState {
		storageValue := ManagedStorageFromPlan(candidate.Plan)
		next := &RunningState{
			Meta:    previous.Meta,
			Status:  StatusRunning,
			Storage: storageValue,
			CurrentRun: fixtureRunFromCandidate(candidate, previous.Operation.IncarnationID,
				previous.Operation.OperationID, storageValue),
			CreationCommit: nil,
			ActiveRound:    nil,
			FailureAudit:   []FailureAuditEntry{},
		}
		asNext(previous, next)
		return next
	}

	t.Run("valid-preflight", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStagePreflight)
		previous := fixtureCreatingState(&candidate)
		requireTransitionOK(t, previous, runningFrom(previous, *previous.Candidate))
	})
	t.Run("missing-preflight", func(t *testing.T) {
		observedCandidate := fixtureCandidate(CandidateStageSpawnObserved)
		previous := fixtureCreatingState(&observedCandidate)
		// running 证据本身合法（用 preflight candidate 构造），但 durable candidate 只停在
		// spawn-observed：没有 VerifiedPreflight 就不允许发布 running。
		next := runningFrom(previous, fixtureCandidate(CandidateStagePreflight))
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("no-candidate", func(t *testing.T) {
		previous := fixtureCreatingState(nil)
		next := fixtureRunningStateFor(fixtureIncarnationID, fixtureOperationID)
		asNext(previous, next)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("nonce-mismatch", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStagePreflight)
		previous := fixtureCreatingState(&candidate)
		next := runningFrom(previous, *previous.Candidate)
		next.CurrentRun.IdentityNonce = strings.Repeat("b", 43)
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
	t.Run("api-pid-mismatch", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStagePreflight)
		previous := fixtureCreatingState(&candidate)
		next := runningFrom(previous, *previous.Candidate)
		next.CurrentRun.APIPID = 9999
		requireTransitionInvalid(t, previous, next, CodeStateTransitionInvalid)
	})
}

// TestTransitionRejectsInvalidNextState 拒绝 next 自身 schema 非法的迁移。
func TestTransitionRejectsInvalidNextState(t *testing.T) {
	previous := fixtureRunningState()
	next := fixtureRunningState()
	next.Attachments = nil
	asNext(previous, next)
	requireTransitionInvalid(t, previous, next, CodeStateSchemaInvalid)
}

// fixtureUUID 返回第 n 个确定性 UUID v4。
func fixtureUUID(n int) string {
	const template = "70000000-0000-4000-8000-000000000000"
	digits := []byte(template)
	suffix := []byte(strconvItoaPadded(n))
	copy(digits[len(digits)-len(suffix):], suffix)
	return string(digits)
}

// strconvItoaPadded 返回 12 位补零的十进制表示。
func strconvItoaPadded(n int) string {
	out := []byte("000000000000")
	for index := len(out) - 1; index >= 0 && n > 0; index-- {
		out[index] = byte('0' + n%10)
		n /= 10
	}
	return string(out)
}
