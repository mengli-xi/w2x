package lifecycle

import (
	"strings"
	"testing"

	"w2x/internal/session"
)

// TestStopGoneProcessWarnsAboutChildren 覆盖正常准入与 checkpoint 恢复，已无主进程也不能暗示子孙全消失。
func TestStopGoneProcessWarnsAboutChildren(t *testing.T) {
	for _, phase := range []string{"running", "stopping", "process-gone", "recovery"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			var id string
			switch phase {
			case "running":
				state, _ := h.seedRunning("gone-warning")
				id = state.ID
			case "stopping":
				id = h.seedStopping([]session.StoppingStage{session.StopProofVerified}).ID
			case "process-gone":
				id = h.seedStopping([]session.StoppingStage{session.StopProofVerified, session.StopProcessGone}).ID
			case "recovery":
				id = h.seedRecoveringStop([]session.StoppingStage{session.StopProofVerified}).ID
			}
			h.identity.remove(seedPID)
			h.control.setIdentity("", false)
			result, err := h.stop(&id)
			if err != nil {
				t.Fatal(err)
			}
			if len(h.process.stopCalls) != 0 {
				t.Fatal("must not signal absent root")
			}
			if _, ok := result.State.(*session.StoppedState); !ok {
				t.Fatalf("state=%T", result.State)
			}
			found := 0
			for _, warning := range result.Warnings {
				if warning.Code == WarningProcessAlreadyGone {
					found++
					for _, text := range []string{"child processes", "may still be running", "heartbeat", "about 40 seconds"} {
						if !strings.Contains(warning.Message, text) {
							t.Errorf("warning must mention %q: %+v", text, warning)
						}
					}
				}
			}
			if found != 1 {
				t.Fatalf("warnings=%+v", result.Warnings)
			}
		})
	}
}
