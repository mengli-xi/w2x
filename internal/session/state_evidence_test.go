package session

import (
	"strings"
	"testing"
)

// TestStateRoundTripWithOptionalEvidence 覆盖各 variant 的可选证据字段。
//
// 这些字段在 fixtureAllStates 里都是空值；这里逐一给出真实取值，保证“带证据的状态”也能严格往返，
// 而不是只有最小样例可读。
func TestStateRoundTripWithOptionalEvidence(t *testing.T) {
	t.Run("creating-with-repair-and-cleanup", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStageSpawnObserved)
		candidate.Repair = &ControlRepair{
			Key:         RepairKey{Kind: RepairPluginEnabled, Protocol: "whistle-plugin-timeout"},
			Expected:    RepairPredicate{Kind: "boolean", Value: true},
			OperationID: fixtureRepairOperationID,
			Stage:       RepairStarted,
		}
		candidate.Cleanup = []CandidateCleanupStep{
			CleanupSidecarsStopped,
			CleanupProcessStopInvoked,
			CleanupWhistleGone,
		}
		state := fixtureCreatingState(&candidate)
		requireStateRoundTrip(t, state)
	})

	t.Run("running-with-creation-commit", func(t *testing.T) {
		state := fixtureRunningState()
		state.CreationCommit = &CreationCommit{
			OperationID:    fixtureOperationID,
			Phase:          "auto-attach-pending",
			AutoAttachPlan: fixtureAutoAttachPlan(),
		}
		requireStateRoundTrip(t, state)
	})

	t.Run("running-with-failure-audit", func(t *testing.T) {
		state := fixtureRunningState()
		state.FailureAudit = []FailureAuditEntry{
			{Code: "SESSION_START_FAILED", Stage: "preflight", OccurredAt: fixtureNow},
			{Code: "SESSION_REPAIR_FAILED", Stage: "publishing-running", OccurredAt: fixtureLater},
		}
		requireStateRoundTrip(t, state)
	})

	t.Run("stopping-with-residual-path-and-pid", func(t *testing.T) {
		state := fixtureStoppingState()
		path := "/Users/tester/.WhistleAppData/w2x/runtime/starting.json"
		pid := 4321
		state.Residuals = []Residual{
			{Kind: ResidualProcess, ReasonCode: "WHISTLE_STILL_RUNNING", PID: &pid},
			{Kind: ResidualStartingMetadata, ReasonCode: "REMOVE_FAILED", Path: &path},
		}
		requireStateRoundTrip(t, state)
	})

	t.Run("running-with-allowlist-plugins", func(t *testing.T) {
		state := fixtureRunningState()
		packageName := "@scope/plugin"
		state.LaunchIntent.Plugins = PluginPlan{
			Mode:      PluginModeAllowlist,
			Requested: []RequestedPlugin{{Protocol: "timeout", PackageName: &packageName}, {Protocol: "log"}},
		}
		requireStateRoundTrip(t, state)
	})

	t.Run("killing-unallocated", func(t *testing.T) {
		state := fixtureKillingState()
		state.Operation.Target = KillingTarget{Kind: KillTargetUnallocated}
		state.Operation.Stage = KillResourcesDeleted
		state.Operation.Resources = KillResources{
			Process:           KillResourceVerifiedAbsent,
			Sidecars:          KillResourceVerifiedAbsent,
			Storage:           KillResourceVerifiedAbsent,
			Runtime:           KillResourceVerifiedAbsent,
			Operations:        KillResourceVerifiedAbsent,
			Config:            KillResourceVerifiedAbsent,
			State:             KillResourceVerifiedAbsent,
			WorkspaceBindings: KillResourceVerifiedAbsent,
		}
		requireStateRoundTrip(t, state)
	})

	t.Run("killing-candidate", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStageSpawnObserved)
		state := fixtureKillingState()
		state.Operation.Target = KillingTarget{Kind: KillTargetCandidate, Candidate: &candidate}
		requireStateRoundTrip(t, state)
	})

	t.Run("killing-allocated-stopped", func(t *testing.T) {
		stopped := fixtureStoppedState()
		storageValue := fixtureStorage()
		state := fixtureKillingState()
		state.Operation.Target = KillingTarget{
			Kind:             KillTargetAllocated,
			Storage:          &storageValue,
			StoppedResources: &stopped.Resources,
		}
		requireStateRoundTrip(t, state)
	})
}

// TestStateRejectsInvalidOptionalEvidence 拒绝可选证据里的非法组合。
func TestStateRejectsInvalidOptionalEvidence(t *testing.T) {
	t.Run("repair-protocol-on-plain-key", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStageSpawnObserved)
		candidate.Repair = &ControlRepair{
			Key:         RepairKey{Kind: RepairHTTPSCapture, Protocol: "timeout"},
			Expected:    RepairPredicate{Kind: "boolean", Value: true},
			OperationID: fixtureRepairOperationID,
			Stage:       RepairStarted,
		}
		requireProtocolError(t, encodeOnly(fixtureCreatingState(&candidate)), CodeStateSchemaInvalid)
	})
	t.Run("repair-false-predicate", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStageSpawnObserved)
		candidate.Repair = &ControlRepair{
			Key:         RepairKey{Kind: RepairRulesEnabled},
			Expected:    RepairPredicate{Kind: "boolean", Value: false},
			OperationID: fixtureRepairOperationID,
			Stage:       RepairVerified,
		}
		requireProtocolError(t, encodeOnly(fixtureCreatingState(&candidate)), CodeStateSchemaInvalid)
	})
	t.Run("cleanup-out-of-order", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStageSpawnStarted)
		candidate.Cleanup = []CandidateCleanupStep{CleanupWhistleGone, CleanupSidecarsStopped}
		requireProtocolError(t, encodeOnly(fixtureCreatingState(&candidate)), CodeStateSchemaInvalid)
	})
	t.Run("cleanup-duplicate", func(t *testing.T) {
		candidate := fixtureCandidate(CandidateStageSpawnStarted)
		candidate.Cleanup = []CandidateCleanupStep{CleanupSidecarsStopped, CleanupSidecarsStopped}
		requireProtocolError(t, encodeOnly(fixtureCreatingState(&candidate)), CodeStateSchemaInvalid)
	})
	t.Run("creation-commit-operation", func(t *testing.T) {
		state := fixtureRunningState()
		state.CreationCommit = &CreationCommit{
			OperationID:    fixtureStopOperationID,
			Phase:          "auto-attach-pending",
			AutoAttachPlan: fixtureAutoAttachPlan(),
		}
		requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
	})
	t.Run("requested-plugins-without-allowlist", func(t *testing.T) {
		state := fixtureRunningState()
		state.LaunchIntent.Plugins = PluginPlan{
			Mode:      PluginModeDisabled,
			Requested: []RequestedPlugin{{Protocol: "timeout"}},
		}
		requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
	})
	t.Run("residual-relative-path", func(t *testing.T) {
		state := fixtureStoppingState()
		path := "runtime/starting.json"
		state.Residuals = []Residual{{Kind: ResidualStartingMetadata, ReasonCode: "REMOVE_FAILED", Path: &path}}
		requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
	})
	t.Run("kill-target-with-both-run-and-stopped", func(t *testing.T) {
		stopped := fixtureStoppedState()
		storageValue := fixtureStorage()
		run := fixtureRunFromCandidate(fixtureCandidate(CandidateStagePreflight), fixtureIncarnationID, fixtureOperationID, storageValue)
		state := fixtureKillingState()
		state.Operation.Target = KillingTarget{
			Kind:             KillTargetAllocated,
			Storage:          &storageValue,
			Run:              &run,
			StoppedResources: &stopped.Resources,
		}
		requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
	})
	t.Run("kill-target-unallocated-with-storage", func(t *testing.T) {
		storageValue := fixtureStorage()
		state := fixtureKillingState()
		state.Operation.Target = KillingTarget{Kind: KillTargetUnallocated, Storage: &storageValue}
		requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
	})
	t.Run("too-many-requested-plugins", func(t *testing.T) {
		state := fixtureRunningState()
		requested := make([]RequestedPlugin, MaxRequestedPlugins+1)
		for index := range requested {
			requested[index] = RequestedPlugin{Protocol: "plugin-" + itoaTest(index)}
		}
		state.LaunchIntent.Plugins = PluginPlan{Mode: PluginModeAllowlist, Requested: requested}
		requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
	})
}

// TestStateRejectsInconsistentKillTarget 拒绝 target 与资源/运行身份不一致的 killing 状态。
func TestStateRejectsInconsistentKillTarget(t *testing.T) {
	state := fixtureKillingState()
	otherStorage := fixtureStorage()
	otherStorage.StorageDir = "/Users/tester/other"
	state.Operation.Target.Storage = &otherStorage
	requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
}

// TestDecodeKillTargetWireShape 校验 kill target 的 wire 形状固定。
func TestDecodeKillTargetWireShape(t *testing.T) {
	document, err := EncodeState(fixtureKillingState())
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	if !strings.Contains(string(document), `"target":{"kind":"allocated","storage":`) {
		t.Fatalf("target wire shape changed: %s", document)
	}
}

// itoaTest 把序号拼成合法的 protocol 名片段。
func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
