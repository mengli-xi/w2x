package create

import (
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/session"
)

// apiPID 是 fake 进程用 server-info 报告的托管 Whistle PID。
const apiPID = 4242

// TestRunRetriesTransientBirthIdentityUnknown 覆盖一次平台命令抖动：第一次 unknown、第二次 live
// 时创建成功，running 持久化的是重试后读到的 token。
func TestRunRetriesTransientBirthIdentityUnknown(t *testing.T) {
	h := newHarness(t, 18080)
	h.identity.scriptFor(apiPID, process.Unknown(process.ReasonTimeout))

	result, err := h.run(Input{Name: "birth-retry", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if h.identity.count(apiPID) != 2 {
		t.Fatalf("observations = %d, want 2 (first unknown, then live)", h.identity.count(apiPID))
	}
	state := h.onlyState()
	running, ok := state.(*session.RunningState)
	if !ok || running.CurrentRun.APIPID != apiPID {
		t.Fatalf("state = %#v", state)
	}
	if running.CurrentRun.ProcessStartID == "" {
		t.Fatalf("processStartId must be persisted: %+v", running.CurrentRun)
	}
	if result.State.ID != running.ID {
		t.Fatalf("result state = %s, want %s", result.State.ID, running.ID)
	}
}

// TestRunReportsBirthIdentityUnknownAfterRetries 覆盖持续性 unknown：用尽重试后报身份不可用，
// details 必须能区分 missing 并带上原因码与尝试次数；回滚照旧执行。
func TestRunReportsBirthIdentityUnknownAfterRetries(t *testing.T) {
	h := newHarness(t, 18080)
	h.identity.scriptFor(apiPID,
		process.Unknown(process.ReasonTimeout),
		process.Unknown(process.ReasonTimeout),
		process.Unknown(process.ReasonTimeout))

	_, err := h.run(Input{Name: "birth-unknown", GlobalPlugins: true})
	pe := h.requireCode(err, CodeProcessIdentityUnavailable)
	if pe.Details["status"] != "unknown" {
		t.Fatalf("details.status = %v, want unknown", pe.Details["status"])
	}
	if pe.Details["reasonCode"] != string(process.ReasonTimeout) {
		t.Fatalf("details.reasonCode = %v", pe.Details["reasonCode"])
	}
	if pe.Details["attempts"] != 3 {
		t.Fatalf("details.attempts = %v, want 3", pe.Details["attempts"])
	}
	if pe.Details["stage"] != "identity" || pe.Details["pid"] != apiPID {
		t.Fatalf("details = %v", pe.Details)
	}
	// 回滚照旧：进程由 stop 路径收尾，creating state 与 name 预留都被删除。
	if h.process.stopped != 1 {
		t.Fatalf("stop calls = %d, want 1", h.process.stopped)
	}
	h.requireNoState()
}

// TestRunReportsMissingBirthIdentityDuringRetry 覆盖重试期间进程消失：这是“进程在端口归属证明
// 之后退出”，必须报 WHISTLE_START_FAILED 而不是身份不可用。
func TestRunReportsMissingBirthIdentityDuringRetry(t *testing.T) {
	h := newHarness(t, 18080)
	h.identity.scriptFor(apiPID,
		process.Unknown(process.ReasonTimeout),
		process.Missing())

	_, err := h.run(Input{Name: "birth-missing", GlobalPlugins: true})
	pe := h.requireCode(err, CodeStartFailed)
	if pe.Code == CodeProcessIdentityUnavailable {
		t.Fatalf("missing must not be reported as identity unavailable: %v", pe)
	}
	if pe.Details["status"] != "missing" {
		t.Fatalf("details.status = %v, want missing", pe.Details["status"])
	}
	if pe.Details["attempts"] != 2 {
		t.Fatalf("details.attempts = %v, want 2", pe.Details["attempts"])
	}
	if pe.Details["stage"] != "identity" || pe.Details["pid"] != apiPID {
		t.Fatalf("details = %v", pe.Details)
	}
	// metadata 记录的 PID 已不存在，回滚可以直接删除 owned artifacts。
	h.requireNoState()
}

// TestRunDoesNotRetryUnknownBirthIdentityScheme 覆盖 live 但 token scheme 未知：确定性事实，
// 不重试，直接身份不可用。
func TestRunDoesNotRetryUnknownBirthIdentityScheme(t *testing.T) {
	h := newHarness(t, 18080)
	h.identity.scriptFor(apiPID, process.Live("freebsd-kvm-v1:1234", process.PrecisionSecond))

	_, err := h.run(Input{Name: "birth-scheme", GlobalPlugins: true})
	pe := h.requireCode(err, CodeProcessIdentityUnavailable)
	if pe.Details["status"] != "unknown-scheme" {
		t.Fatalf("details.status = %v, want unknown-scheme", pe.Details["status"])
	}
	if pe.Details["attempts"] != 1 {
		t.Fatalf("details.attempts = %v, want 1 (no retry for unknown scheme)", pe.Details["attempts"])
	}
	h.requireNoState()
}

// TestRunStopsBirthIdentityRetryAtDeadline 覆盖启动 deadline 先到：已经用掉一次观察后不再重试，
// 直接按 unknown 上报并回滚。
func TestRunStopsBirthIdentityRetryAtDeadline(t *testing.T) {
	h := newHarness(t, 18080)
	h.identity.scriptFor(apiPID, process.Unknown(process.ReasonTimeout))
	// 第一次身份观察之后把注入时钟推过整个启动预算：再重试就会越过 deadline。
	h.identity.onObserve = func(pid int, count int) {
		if pid == apiPID && count == 1 {
			h.clock.advance(h.deps.Limits.StartDeadline + time.Second)
		}
	}

	_, err := h.run(Input{Name: "birth-deadline", GlobalPlugins: true})
	pe := h.requireCode(err, CodeProcessIdentityUnavailable)
	if pe.Details["status"] != "unknown" || pe.Details["reasonCode"] != string(process.ReasonTimeout) {
		t.Fatalf("details = %v", pe.Details)
	}
	if pe.Details["attempts"] != 1 {
		t.Fatalf("details.attempts = %v, want 1 (deadline stops retry)", pe.Details["attempts"])
	}
	h.requireNoState()
}

// TestRunDoesNotRetryDeterministicBirthUnknown 确定性失败不再消费重读预算，公开 details 字段不变。
func TestRunDoesNotRetryDeterministicBirthUnknown(t *testing.T) {
	for _, reason := range []process.UnknownReason{process.ReasonPermissionDenied, process.ReasonMalformedPlatformData, process.ReasonUnsupportedPlatform, process.ReasonCrossOrUnknownScheme} {
		t.Run(string(reason), func(t *testing.T) {
			h := newHarness(t, 18080)
			h.identity.scriptFor(apiPID, process.Unknown(reason))
			_, err := h.run(Input{Name: "birth-deterministic", GlobalPlugins: true})
			pe := h.requireCode(err, CodeProcessIdentityUnavailable)
			if pe.Details["status"] != "unknown" || pe.Details["reasonCode"] != string(reason) || pe.Details["attempts"] != 1 {
				t.Fatalf("details=%v", pe.Details)
			}
			h.requireNoState()
		})
	}
}
