package kill

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// TestKillGoneProcessWarnsAboutChildren 通过 kill 入口断言：不追子孙、照常删状态，但不能暗示全树已退出。
func TestKillGoneProcessWarnsAboutChildren(t *testing.T) {
	for _, phase := range []string{"running", "stop-recovery", "stop-process-gone", "kill-resume"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			var id, storageDir string
			var wantDetails protocol.Object
			switch phase {
			case "running":
				running, p := h.seedRunning("gone-warning")
				id, storageDir = running.ID, p.StorageDir
			case "stop-recovery", "stop-process-gone":
				checkpoints := []session.StoppingStage{session.StopProofVerified}
				if phase == "stop-process-gone" {
					checkpoints = append(checkpoints, session.StopProcessGone)
				}
				state, p := h.seedRecoveringStop("gone-warning", checkpoints)
				id, storageDir = state.ID, p.StorageDir
				handle, err := h.locks.Acquire(storage.SessionLockResource(id), lock.OperationSessionKill, "60000000-0000-4000-8000-000000000987")
				if err != nil {
					t.Fatal(err)
				}
				next := *state
				next.Revision++
				pid, path := seedPID+1, "/not-public"
				next.Residuals = []session.Residual{
					{Kind: session.ResidualProcess, ReasonCode: "descendant-still-alive", PID: &pid},
					{Kind: session.ResidualConfig, ReasonCode: "CONFIG_REMOVE_FAILED", Path: &path},
					{Kind: session.ResidualProcess, ReasonCode: "descendant-exit-unconfirmed"},
					{Kind: session.ResidualProcess, ReasonCode: "descendant-still-alive"},
				}
				err = h.repo.CompareAndSwapState(handle, state.Revision, &next)
				_ = h.locks.Release(handle)
				if err != nil {
					t.Fatal(err)
				}
				wantDetails = protocol.Object{"previousProcessResidualReasonCodes": []string{"descendant-still-alive", "descendant-exit-unconfirmed"}}
			case "kill-resume":
				running, p := h.seedRunning("gone-warning")
				state, _, _ := h.seedKillingFrom(running, running.Storage, p, &running.CurrentRun, nil, nil, killingProgress{})
				id, storageDir = state.ID, p.StorageDir
			}
			h.identity.remove(seedPID)
			h.control.setIdentity("", false)
			result, err := h.kill(id, false)
			if err != nil {
				t.Fatal(err)
			}
			if h.process.stopCount() != 0 || result.Receipt.Resources.Process != killstore.StatusAbsent {
				t.Fatalf("must not stop absent root: calls=%d resources=%+v", h.process.stopCount(), result.Receipt.Resources)
			}
			if h.state(id) != nil {
				t.Fatal("state must be deleted")
			}
			if _, err := os.Stat(storageDir); !os.IsNotExist(err) {
				t.Fatalf("storage must be deleted: %v", err)
			}
			found := 0
			for _, warning := range result.Warnings {
				if warning.Code != WarningProcessAlreadyGone {
					continue
				}
				found++
				for _, text := range []string{"no signal was sent", "child processes", "may still be running", "heartbeat", "about 40 seconds"} {
					if !strings.Contains(warning.Message, text) {
						t.Errorf("warning must mention %q: %+v", text, warning)
					}
				}
				if !reflect.DeepEqual(warning.Details, wantDetails) {
					t.Errorf("details=%#v want %#v", warning.Details, wantDetails)
				}
			}
			if found != 1 {
				t.Fatalf("warnings=%+v", result.Warnings)
			}
		})
	}
}
