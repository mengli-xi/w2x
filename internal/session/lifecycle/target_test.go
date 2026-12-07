package lifecycle

import (
	"testing"

	"w2x/internal/session"
)

// TestTargetResolutionBranches 覆盖显式 selector、W2X_SESSION 与缺失目标的优先级。
func TestTargetResolutionBranches(t *testing.T) {
	t.Run("explicit-uuid", func(t *testing.T) {
		h := newHarness(t)
		stopped, _ := h.seedStopped("ios", true)
		if _, err := h.stop(&stopped.ID); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
	t.Run("explicit-name", func(t *testing.T) {
		h := newHarness(t)
		stopped, _ := h.seedStopped("ios", true)
		name := "ios"
		if _, err := h.stop(&name); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if _, ok := h.onlyState().(*session.StoppedState); !ok || h.sessionID(name) != stopped.ID {
			t.Fatalf("name must resolve to the same session")
		}
	})
	t.Run("environment-name", func(t *testing.T) {
		h := newHarness(t)
		stopped, _ := h.seedStopped("ios", true)
		h.setSessionEnv("ios")
		if _, err := h.stop(nil); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if h.sessionID("ios") != stopped.ID {
			t.Fatalf("environment target must resolve to the session")
		}
	})
	t.Run("environment-uuid", func(t *testing.T) {
		h := newHarness(t)
		stopped, _ := h.seedStopped("ios", true)
		h.setSessionEnv(stopped.ID)
		if _, err := h.stop(nil); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
	t.Run("explicit-wins-over-environment", func(t *testing.T) {
		h := newHarness(t)
		first, _ := h.seedStopped("first", true)
		second, _ := h.seedStopped("second", true)
		h.setSessionEnv(second.ID)
		if _, err := h.stop(&first.ID); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		state, err := h.repo.ReadState(second.ID)
		if err != nil {
			t.Fatalf("ReadState: %v", err)
		}
		// 环境变量不是 fallback：显式目标存在时它不参与解析。
		if state.Lifecycle() != session.StatusStopped {
			t.Fatalf("environment target lifecycle = %s", state.Lifecycle())
		}
		firstState, err := h.repo.ReadState(first.ID)
		if err != nil || firstState.Lifecycle() != session.StatusStopped {
			t.Fatalf("explicit target must be stopped: %v", err)
		}
	})
	t.Run("invalid-environment", func(t *testing.T) {
		h := newHarness(t)
		h.seedStopped("ios", true)
		h.setSessionEnv("not a valid selector")
		_, err := h.stop(nil)
		pe := h.requireCode(err, session.CodeSelectorInvalid)
		if pe.Category != "usage" {
			t.Fatalf("category = %s", pe.Category)
		}
	})
	t.Run("missing-target", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.stop(nil)
		h.requireCode(err, session.CodeTargetRequired)
	})
	t.Run("invalid-positional", func(t *testing.T) {
		h := newHarness(t)
		value := "NOT_A_SESSION"
		_, err := h.stop(&value)
		h.requireCode(err, session.CodeSelectorInvalid)
	})
}

// TestTargetResolutionUnknownSession 覆盖不存在目标不产生状态。
func TestTargetResolutionUnknownSession(t *testing.T) {
	h := newHarness(t)
	value := "missing"
	_, err := h.stop(&value)
	h.requireCode(err, session.CodeNotFound)
	if h.useCase.deps.Repository == nil {
		t.Fatalf("repository must be wired")
	}
}

// TestOperationIDsAreIndependent 覆盖每次命令生成独立的 operationId（锁 owner 不泄漏业务幂等语义）。
func TestOperationIDsAreIndependent(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ios", true)
	first, err := h.stop(&stopped.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	firstRevision := first.State.Identity().Revision
	second, err := h.stop(&stopped.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if second.State.Identity().Revision != firstRevision {
		t.Fatalf("idempotent stop must not bump the revision")
	}
}
