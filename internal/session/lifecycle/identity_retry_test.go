package lifecycle

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// transientIdentity 在每次真实采集前注入一次 io-failed；执行失败与 timeout 共用暂时失败策略。
type transientIdentity struct {
	process.Identity
	calls int
}

func (f *transientIdentity) Observe(pid int) process.Observation {
	f.calls++
	if f.calls%2 == 1 {
		return process.Unknown(process.ReasonIOFailed)
	}
	return f.Identity.Observe(pid)
}

func TestStopRetriesIdentityWithoutRepeatingStop(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("retry-birth")
	identity := &transientIdentity{Identity: h.identity}
	h.deps.Identity = identity
	useCase, err := New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	h.useCase = useCase
	_, err = h.stop(&running.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if identity.calls != 4 || len(h.process.stopCalls) != 1 {
		t.Fatalf("reads=%d stops=%d", identity.calls, len(h.process.stopCalls))
	}
}

// TestEnsureHealthyBirthRetry 使用真实 proc 证明链，防止只测 fake 的成功返回而漏掉 API PID 重读。
func TestEnsureHealthyBirthRetry(t *testing.T) {
	h := newHarness(t)
	running, p := h.seedRunning("retry-health")
	h.control.setIdentity(seedNonce, true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/server-info":
			_ = json.NewEncoder(w).Encode(map[string]any{"ec": 0, "server": map[string]any{"pid": seedPID, "port": p.Port, "version": p.Installation.Version, "bip": "0.0.0.0"}})
		case "/cgi-bin/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "whistle", "version": p.Installation.Version, "storage": p.EncodedStorage})
		default:
			h.control.handler()(w, r)
		}
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	client, err := control.New(port)
	if err != nil {
		t.Fatal(err)
	}
	identity := &transientIdentity{Identity: h.identity}
	adapter := proc.New(proc.Options{Identity: identity, Sleep: func(context.Context, time.Duration) bool { return true }})
	h.process.setScript(processScript{ownershipProve: func(ctx context.Context, p plan.Plan) (proc.Ownership, *proc.ProofFailure) {
		return adapter.ProveOwnership(ctx, p, client)
	}})
	if err := h.useCase.EnsureHealthy(context.Background(), running.ID); err != nil {
		t.Fatalf("EnsureHealthy: %v", err)
	}
	if identity.calls != 4 || h.process.proofCalls != 1 || len(h.process.stopCalls) != 0 {
		t.Fatalf("reads=%d proofs=%d stops=%d", identity.calls, h.process.proofCalls, len(h.process.stopCalls))
	}
}

// TestEnsureHealthyIdentityBudgetExhaustionIsNotCancellation 内部 deadline 耗尽不等于用户取消。
func TestEnsureHealthyIdentityBudgetExhaustionIsNotCancellation(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("birth-deadline")
	h.deps.Limits.ProofDeadline = time.Nanosecond
	u, err := New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	h.process.setScript(processScript{ownershipProve: func(ctx context.Context, _ plan.Plan) (proc.Ownership, *proc.ProofFailure) {
		<-ctx.Done()
		return proc.Ownership{}, &proc.ProofFailure{Reason: "API_PID_NOT_LIVE"}
	}})
	pe := h.requireCode(u.EnsureHealthy(context.Background(), running.ID), CodeRunningUnhealthy)
	if pe.Details["health"] != "unreachable" || pe.Details["reasonCode"] != "API_PID_NOT_LIVE" || h.process.proofCalls != 1 {
		t.Fatalf("details=%v proofs=%d", pe.Details, h.process.proofCalls)
	}
}
