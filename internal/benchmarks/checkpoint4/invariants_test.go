package checkpoint4

import "testing"

// TestIdleInvariantRequiresZeroGetData 覆盖场景 1 的硬门槛。
func TestIdleInvariantRequiresZeroGetData(t *testing.T) {
	pass := EvaluateScenarioInvariants(ScenarioFacts{
		ID:                      ScenarioIdleBaseline,
		GetDataCounterAvailable: true,
		GetDataDelta:            0,
		Cleanup: CleanupReport{
			SessionKillOK: true,
			IdentityChecks: []IdentityCheck{
				{PID: 42, Before: "darwin-ps-v1:1:2", AfterStatus: "missing"},
			},
		},
	})
	assertInvariant(t, pass, InvariantNoGetDataWithoutWaits, InvariantStatusPass)

	fail := EvaluateScenarioInvariants(ScenarioFacts{
		ID:                      ScenarioIdleBaseline,
		GetDataCounterAvailable: true,
		GetDataDelta:            3,
		Cleanup:                 CleanupReport{SessionKillOK: true, IdentityVerified: true},
	})
	assertInvariant(t, fail, InvariantNoGetDataWithoutWaits, InvariantStatusFail)

	unavailable := EvaluateScenarioInvariants(ScenarioFacts{
		ID:      ScenarioIdleBaseline,
		Cleanup: CleanupReport{SessionKillOK: true, IdentityVerified: true},
	})
	assertInvariant(t, unavailable, InvariantNoGetDataWithoutWaits, InvariantStatusFail)
}

// TestWaitCleanupInvariant 覆盖 wait 退出与状态文件删除。
func TestWaitCleanupInvariant(t *testing.T) {
	exited := 0
	pass := EvaluateScenarioInvariants(ScenarioFacts{
		ID:       ScenarioURLPushdown,
		HasWaits: true,
		Waits: []WaitCleanupFact{
			{Label: "url", Exited: true, Reaped: true, ExitCode: &exited},
		},
		Cleanup: CleanupReport{SessionKillOK: true, IdentityVerified: true},
	})
	assertInvariant(t, pass, InvariantWaitExitsAndStateFileRemoved, InvariantStatusPass)

	fail := EvaluateScenarioInvariants(ScenarioFacts{
		ID:       ScenarioURLPushdown,
		HasWaits: true,
		Waits: []WaitCleanupFact{
			{Label: "url", Exited: true, Reaped: true, ExitCode: &exited,
				RemainingStateFiles: []string{"/tmp/x.json"}},
		},
		Cleanup: CleanupReport{SessionKillOK: true, IdentityVerified: true},
	})
	assertInvariant(t, fail, InvariantWaitExitsAndStateFileRemoved, InvariantStatusFail)
}

// TestResidualCleanupInvariant 覆盖残留进程/临时文件的三种失败证据。
func TestResidualCleanupInvariant(t *testing.T) {
	ok := EvaluateScenarioInvariants(ScenarioFacts{
		ID: ScenarioIdleBaseline,
		Cleanup: CleanupReport{
			SessionKillOK:    true,
			IdentityVerified: true,
			IdentityChecks: []IdentityCheck{
				{PID: 42, Before: "token", AfterStatus: "missing"},
				{PID: 43, Before: "token", AfterStatus: "live", After: "token"},
			},
		},
	})
	assertInvariant(t, ok, InvariantNoResidualProcessOrTempFile, InvariantStatusFail)

	pass := EvaluateScenarioInvariants(ScenarioFacts{
		ID: ScenarioIdleBaseline,
		Cleanup: CleanupReport{
			SessionKillOK:    true,
			IdentityVerified: true,
			IdentityChecks: []IdentityCheck{
				{PID: 42, Before: "token", AfterStatus: "missing"},
			},
		},
	})
	assertInvariant(t, pass, InvariantNoResidualProcessOrTempFile, InvariantStatusPass)

	unknown := EvaluateScenarioInvariants(ScenarioFacts{
		ID: ScenarioIdleBaseline,
		Cleanup: CleanupReport{
			SessionKillOK:    true,
			IdentityVerified: true,
			IdentityChecks: []IdentityCheck{
				{PID: 42, Before: "token", AfterStatus: "unknown"},
			},
		},
	})
	assertInvariant(t, unknown, InvariantNoResidualProcessOrTempFile, InvariantStatusFail)

	artifacts := EvaluateScenarioInvariants(ScenarioFacts{
		ID: ScenarioIdleBaseline,
		Cleanup: CleanupReport{
			SessionKillOK:     true,
			IdentityVerified:  true,
			ResidualArtifacts: []string{"/tmp/workspace"},
		},
	})
	assertInvariant(t, artifacts, InvariantNoResidualProcessOrTempFile, InvariantStatusFail)

	unverified := EvaluateScenarioInvariants(ScenarioFacts{
		ID: ScenarioIdleBaseline,
		Cleanup: CleanupReport{
			SessionKillOK: true,
		},
	})
	assertInvariant(t, unverified, InvariantNoResidualProcessOrTempFile, InvariantStatusFail)
}

// assertInvariant 断言某条不变量的状态。
func assertInvariant(t *testing.T, invariants []Invariant, id, want string) {
	t.Helper()
	for _, invariant := range invariants {
		if invariant.ID != id {
			continue
		}
		if invariant.Status != want {
			t.Fatalf("%s status = %s, want %s (%s)", id, invariant.Status, want, invariant.Evidence)
		}
		if invariant.Evidence == "" {
			t.Fatalf("%s has no evidence", id)
		}
		return
	}
	t.Fatalf("invariant %s is missing from %+v", id, invariants)
}
