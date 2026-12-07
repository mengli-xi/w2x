package lifecycle

import (
	"context"
	"strings"
	"testing"

	"w2x/internal/config/materialize"
	"w2x/internal/protocol"
	"w2x/internal/session"
)

// startWithRules 用给定的 rebuild 意图执行一次 start。
func (h *harness) startWithRules(selector *string, port string, rebuild bool) (Result, error) {
	h.t.Helper()
	return h.useCase.Start(context.Background(), StartInput{
		Session:      selector,
		Port:         port,
		PortProvided: port != "",
		RebuildRules: rebuild,
	})
}

// TestStartReconcilesRulesBeforePublishedRunning 锁定“物化在 running 之前”。
func TestStartReconcilesRulesBeforePublishedRunning(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ios", true)
	result, err := h.startWithRules(&stopped.ID, "", false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, ok := result.State.(*session.RunningState); !ok {
		t.Fatalf("state = %T", result.State)
	}
	calls := h.rules.callLog()
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "reconcile:") {
		t.Fatalf("rules calls = %v", calls)
	}
	if h.rules.rebuilds != 0 {
		t.Fatalf("rebuilds = %d, want 0", h.rules.rebuilds)
	}
}

// TestStartRebuildRulesUsesRebuild 覆盖 `--rebuild-rules` 走 Rebuild 而不是 known-pending 收敛。
func TestStartRebuildRulesUsesRebuild(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ios", true)
	if _, err := h.startWithRules(&stopped.ID, "", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	calls := h.rules.callLog()
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "rebuild:") {
		t.Fatalf("rules calls = %v", calls)
	}
	if h.rules.rebuilds != 1 {
		t.Fatalf("rebuilds = %d", h.rules.rebuilds)
	}
}

// TestStartRulesDriftRollsBackToStopped 覆盖 drift 失败回到 stopped 并保留原始 code。
func TestStartRulesDriftRollsBackToStopped(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ios", true)
	h.rules.reconcileErr = protocol.NewError(protocol.CategoryOperational,
		materialize.CodeArtifactDrift, "managed rules drifted", protocol.Object{"sessionId": stopped.ID})
	_, err := h.startWithRules(&stopped.ID, "", false)
	if err == nil {
		t.Fatal("drift was not reported")
	}
	pe := protocol.FromError(err)
	if pe.Code != materialize.CodeArtifactDrift {
		t.Fatalf("code = %s", pe.Code)
	}
	if pe.Details["resultingLifecycle"] != string(session.StatusStopped) {
		t.Fatalf("details = %v", pe.Details)
	}
	state, readErr := h.repo.ReadState(stopped.ID)
	if readErr != nil || state == nil {
		t.Fatalf("ReadState: %v err=%v", state, readErr)
	}
	if state.Lifecycle() != session.StatusStopped {
		t.Fatalf("lifecycle = %s, want stopped", state.Lifecycle())
	}
}

// TestStartRebuildRulesRejectedForRunning 覆盖 running 必须改用 `rules rebuild`。
func TestStartRebuildRulesRejectedForRunning(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("ios")
	_, err := h.startWithRules(&running.ID, "", true)
	if err == nil {
		t.Fatal("--rebuild-rules on a running session was accepted")
	}
	pe := protocol.FromError(err)
	if pe.Code != CodeRebuildRulesRequiresStopped {
		t.Fatalf("code = %s", pe.Code)
	}
	if len(h.rules.callLog()) != 0 {
		t.Fatalf("rules calls = %v", h.rules.callLog())
	}
}

// TestLifecycleDefaultsProductionRulesPort 覆盖生产装配：不注入 Rules 时 New 必须补齐真实实现。
func TestLifecycleDefaultsProductionRulesPort(t *testing.T) {
	h := newHarness(t)
	deps := h.deps
	deps.Rules = nil
	useCase, err := New(deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if useCase.deps.Rules == nil {
		t.Fatal("production Rules materializer was not constructed")
	}
	if err := useCase.deps.Rules.ReconcileStart(context.Background(), materialize.Input{}); err == nil {
		t.Fatal("real materializer accepted an empty input")
	}
}
