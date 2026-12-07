package kill

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

func TestKillIncompleteIncludesStopResiduals(t *testing.T) {
	h := newHarness(t)
	running, p := h.seedRunning("stop-residuals")
	h.process.setStopResult(proc.StopResult{Proven: true, MainPID: seedPID, Reason: "main-exit-unconfirmed", Residuals: []proc.Residual{
		{Kind: proc.ResidualProcess, Target: "pid:4242", Reason: "main-exit-unconfirmed"},
		{Kind: proc.ResidualArtifact, Target: "starting-metadata", Reason: "METADATA_UNSAFE"},
	}})
	_, err := h.kill(running.ID, false)
	pe := h.requireCode(err, CodeKillIncomplete)
	want := []protocol.Object{{"kind": "process", "pid": 4242, "reasonCode": "main-exit-unconfirmed"}, {"kind": "starting-metadata", "reasonCode": "METADATA_UNSAFE"}}
	if !reflect.DeepEqual(pe.Details["residuals"], want) {
		t.Fatalf("residuals=%#v want %#v", pe.Details["residuals"], want)
	}
	if pe.Details["pendingStep"] != string(killstore.StepProcess) || pe.Details["reasonCode"] != "STOP_INCOMPLETE" || pe.Details["retryable"] != true {
		t.Fatalf("details=%v", pe.Details)
	}
	if state := h.state(running.ID); state == nil || state.Lifecycle() != session.StatusKilling {
		t.Fatalf("state=%v", state)
	}
	if _, err := os.Stat(p.StorageDir); err != nil {
		t.Fatalf("storage must be retained: %v", err)
	}
	if h.process.stopCount() != 1 {
		t.Fatalf("Stop calls=%d", h.process.stopCount())
	}
}

func TestKillIncompleteDoesNotInventStopResiduals(t *testing.T) {
	for _, step := range []killstore.Step{killstore.StepProcess, killstore.StepStorage} {
		pe := killIncompleteError(killstore.Receipt{PendingStep: &step}, false, "BUDGET_EXHAUSTED")
		residuals, exists := pe.Details["residuals"]
		if step == killstore.StepProcess {
			if !exists || !reflect.DeepEqual(residuals, []protocol.Object{}) {
				t.Fatalf("process details=%v", pe.Details)
			}
		} else if exists {
			t.Fatalf("storage details must not include stop residuals: %v", pe.Details)
		}
	}
}

// stopDiagnosticProcess 保留 Stop 同时返回结果与错误的边界语义，不丢弃整体 Reason。
type stopDiagnosticProcess struct {
	*fakeProcess
	result proc.StopResult
	err    error
}

func (p stopDiagnosticProcess) Stop(context.Context, plan.Plan, *control.Client) (proc.StopResult, error) {
	return p.result, p.err
}

func TestKillSynthesizesStopReasonsAcrossFailures(t *testing.T) {
	stableErr := protocol.NewError(protocol.CategoryOperational, "SESSION_PROCESS_GUARD_FAILED", "guard failed", nil)
	for _, tc := range []struct {
		name        string
		result      proc.StopResult
		err         error
		top, reason string
	}{
		{"incomplete reason", proc.StopResult{Proven: true, Reason: "main-still-alive"}, nil, "STOP_INCOMPLETE", "main-still-alive"},
		{"incomplete fallback", proc.StopResult{Proven: true}, nil, "STOP_INCOMPLETE", "stop-incomplete"},
		{"unproven reason", proc.StopResult{Reason: "METADATA_PID_IDENTITY_UNKNOWN"}, nil, "OWNERSHIP_UNPROVEN", "METADATA_PID_IDENTITY_UNKNOWN"},
		{"unproven empty", proc.StopResult{}, nil, "OWNERSHIP_UNPROVEN", ""},
		{"error reason", proc.StopResult{Reason: "root-missing"}, stableErr, "STOP_COMMAND_FAILED", "root-missing"},
		{"error code", proc.StopResult{}, stableErr, "STOP_COMMAND_FAILED", "SESSION_PROCESS_GUARD_FAILED"},
		{"untyped error", proc.StopResult{}, errors.New("secret raw error"), "STOP_COMMAND_FAILED", protocol.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			running, _ := h.seedRunning("stop-reason")
			h.deps.Process = stopDiagnosticProcess{fakeProcess: h.process, result: tc.result, err: tc.err}
			h.useCase = h.newUseCase()
			_, err := h.kill(running.ID, false)
			pe := h.requireCode(err, CodeKillIncomplete)
			want := []protocol.Object{}
			if tc.reason != "" {
				want = append(want, protocol.Object{"kind": "process", "reasonCode": tc.reason})
			}
			if pe.Details["reasonCode"] != tc.top || !reflect.DeepEqual(pe.Details["residuals"], want) {
				t.Fatalf("details=%v want residuals=%v", pe.Details, want)
			}
		})
	}
}
