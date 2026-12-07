package lifecycle

import (
	"context"
	"net"
	"testing"

	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// 本文件的用例覆盖 `EnsureHealthy`（running Session 的只读健康探测）在有界重试上的语义。
//
// 触发场景是 CP5 的宿主机实测：背景流量把 load average 推到 10–15 时，Whistle 的 control 端点
// 偶尔单次超过 per-request 2 秒（control.DefaultRequestTimeout），一次 `traffic detail` 因此以
// SESSION_RUNNING_UNHEALTHY 失败，而同场景其它 detail 成功——那是排队延迟，不是实例不健康。
// 重试只覆盖传输失败（超时/连接失败）；身份不一致、元数据漂移、进程不在仍然立即失败。

// requireLoopbackListen 在沙箱不允许绑定 127.0.0.1 时跳过。
//
// 本文件的探测要跑真实 control HTTP（`probeRunning` 的 Capabilities 走真实客户端），不能用测试
// 专用的身份/健康实现替代，所以检测到绑定失败时跳过并写明原因。
func requireLoopbackListen(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("sandbox cannot bind loopback, skipping control API probe test: %v", err)
	}
	_ = listener.Close()
}

// TestEnsureHealthyRetriesTransientProbeFailure 覆盖“第一次探测超时、第二次成功”。
func TestEnsureHealthyRetriesTransientProbeFailure(t *testing.T) {
	requireLoopbackListen(t)
	h := newHarness(t)
	running, _ := h.seedRunning(h.uniqueName("probe"))
	attempts := 0
	h.process.setScript(processScript{
		ownershipProve: func(_ context.Context, p plan.Plan) (proc.Ownership, *proc.ProofFailure) {
			attempts++
			if attempts == 1 {
				// 与真实路径一致：单次 control 请求超时在证明链里折叠成 API_*_UNAVAILABLE。
				return proc.Ownership{}, &proc.ProofFailure{Reason: "API_SERVER_INFO_UNAVAILABLE", Transient: true}
			}
			return defaultOwnershipProof(p), nil
		},
	})

	if err := h.useCase.EnsureHealthy(context.Background(), running.ID); err != nil {
		t.Fatalf("EnsureHealthy must tolerate one transient probe failure: %v", err)
	}
	if h.process.proofCalls != 2 {
		t.Fatalf("proof calls = %d, want 2 (initial attempt + one bounded retry)", h.process.proofCalls)
	}
}

// TestEnsureHealthyReportsPersistentTransientFailure 覆盖“持续不可达”：有界重试后仍然失败。
func TestEnsureHealthyReportsPersistentTransientFailure(t *testing.T) {
	requireLoopbackListen(t)
	h := newHarness(t)
	running, _ := h.seedRunning(h.uniqueName("probe"))
	h.process.setScript(processScript{
		ownershipProve: func(context.Context, plan.Plan) (proc.Ownership, *proc.ProofFailure) {
			return proc.Ownership{}, &proc.ProofFailure{Reason: "API_STATUS_UNAVAILABLE", Transient: true}
		},
	})

	err := h.useCase.EnsureHealthy(context.Background(), running.ID)
	pe := h.requireCode(err, CodeRunningUnhealthy)
	if pe.Details["health"] != "unreachable" || pe.Details["reasonCode"] != "API_STATUS_UNAVAILABLE" {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.proofCalls != 2 {
		t.Fatalf("proof calls = %d, want 2 bounded attempts", h.process.proofCalls)
	}
}

// TestEnsureHealthyDoesNotRetryIdentityMismatch 覆盖 fail-closed：身份不一致立即失败，不重试。
func TestEnsureHealthyDoesNotRetryIdentityMismatch(t *testing.T) {
	requireLoopbackListen(t)
	h := newHarness(t)
	running, _ := h.seedRunning(h.uniqueName("probe"))
	h.process.setScript(processScript{
		ownershipProve: func(context.Context, plan.Plan) (proc.Ownership, *proc.ProofFailure) {
			return proc.Ownership{}, &proc.ProofFailure{Reason: "API_IDENTITY_MISMATCH"}
		},
	})

	err := h.useCase.EnsureHealthy(context.Background(), running.ID)
	pe := h.requireCode(err, CodeRunningUnhealthy)
	if pe.Details["health"] != "identity-mismatch" {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.proofCalls != 1 {
		t.Fatalf("proof calls = %d, want 1 (identity mismatch must not be retried)", h.process.proofCalls)
	}
}

// TestEnsureHealthyRetriesUnreachableCapabilityProbe 覆盖能力探测阶段的传输失败同样有界重试。
func TestEnsureHealthyRetriesUnreachableCapabilityProbe(t *testing.T) {
	h := newHarness(t)
	// 端口 1 上没有监听者：Capabilities 会得到 failure.Kind=unreachable，不需要绑定本地端口。
	closed, err := control.New(1)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	h.deps.ControlClient = func(int) (*control.Client, error) { return closed, nil }
	useCase, newErr := New(h.deps)
	if newErr != nil {
		t.Fatalf("lifecycle.New: %v", newErr)
	}
	h.useCase = useCase
	running, _ := h.seedRunning(h.uniqueName("probe"))
	h.process.setScript(processScript{
		ownershipProve: func(_ context.Context, p plan.Plan) (proc.Ownership, *proc.ProofFailure) {
			return defaultOwnershipProof(p), nil
		},
	})

	err = h.useCase.EnsureHealthy(context.Background(), running.ID)
	pe := h.requireCode(err, CodeRunningUnhealthy)
	if pe.Details["health"] != "unreachable" {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.proofCalls != 2 {
		t.Fatalf("proof calls = %d, want 2 bounded attempts", h.process.proofCalls)
	}
}
