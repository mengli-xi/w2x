package wait

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/observe"
	"w2x/internal/whistle/getdata"
)

// TestPrepareFixesRunAndStartingPoint 覆盖准备的 ready 字段与起点固定。
//
// 起点来自一次 `count=0` 探针：缓存已有记录时是 policy 的 whistle-end-id，ready 只带 COMMANDS §3.1
// 的六个字段，不带身份 nonce 或过滤表达式。
func TestPrepareFixesRunAndStartingPoint(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(stringPtr("1000"), fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	ready := observation.Ready()
	if ready.Mode != ModeTraffic || ready.ObservationID != fixtureObservationID ||
		ready.SessionID != fixtureSessionID || ready.SourceEpoch != fixtureIncarnation {
		t.Fatalf("ready = %+v", ready)
	}
	if ready.BoundaryKind != observe.BoundaryEndID {
		t.Fatalf("boundaryKind = %s, want %s", ready.BoundaryKind, observe.BoundaryEndID)
	}
	if !session.ValidTimestamp(ready.ReadyAt) {
		t.Fatalf("readyAt %q is not a canonical timestamp", ready.ReadyAt)
	}
	if h.getdata.probes() != 1 {
		t.Fatalf("endId probes = %d, want 1", h.getdata.probes())
	}
	// ready 是 Agent 可见的握手帧：不能携带身份 nonce 或完整过滤表达式。
	encoded, err := json.Marshal(ready)
	if err != nil {
		t.Fatalf("marshal ready: %v", err)
	}
	if strings.Contains(string(encoded), fixtureNonce) || strings.Contains(string(encoded), "example.test") {
		t.Fatalf("ready leaks identity or filter: %s", encoded)
	}
}

// TestPrepareEmptyCacheBoundary 覆盖空缓存：起点是“从缓存开头读”，boundaryKind 为 empty。
func TestPrepareEmptyCacheBoundary(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if ready := observation.Ready(); ready.BoundaryKind != observe.BoundaryEmpty {
		t.Fatalf("boundaryKind = %s, want %s", ready.BoundaryKind, observe.BoundaryEmpty)
	}
}

// TestPrepareEnforcesBudget 覆盖准备总预算：超了报 get-data 的 request-timeout，而不是取消或内部错误。
func TestPrepareEnforcesBudget(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.entry.deps.Limits.PrepareBudget = time.Nanosecond
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	_, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err == nil {
		t.Fatal("Prepare accepted an exhausted budget")
	}
	failure := protocol.FromError(err)
	if failure.Code != getdata.ReasonRequestTimeout.Code() {
		t.Fatalf("code = %s, want %s", failure.Code, getdata.ReasonRequestTimeout.Code())
	}
	if _, ok := failure.Details["budgetMs"]; !ok {
		t.Fatalf("details = %v, want budgetMs", failure.Details)
	}
}

// TestPrepareCancellationDuringAdmissionIsCancelled 覆盖准备阶段被 SIGINT/SIGTERM 取消。
//
// 取消落在准入的 HTTP 探测里时，底层只会给出“控制 API 不可达/探测失败”这类失败（本用例用
// SESSION_RUNNING_UNHEALTHY 模拟折出来的错误）。父 ctx 已取消就必须按取消返回，让框架映射成
// CLI_COMMAND_CANCELLED、exit 1；否则 Agent 会误以为 Session 不健康而重启它。
func TestPrepareCancellationDuringAdmissionIsCancelled(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.session.setHealthErr(protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY",
		"Running session failed the full ensure-running probe", nil))
	h.session.setHealthHook(cancel)
	_, err := h.entry.Prepare(ctx, options(t, "example.test", 1, 30*time.Second))
	failure := protocol.FromError(err)
	if failure == nil || failure.Code != protocol.CodeCancelled {
		t.Fatalf("error = %v, want %s", err, protocol.CodeCancelled)
	}
}

// TestPrepareCancellationDuringProbeIsCancelled 覆盖取消落在起点探针（get-data）里的情形。
//
// 探针返回“请求失败”而 ctx 在同一时刻被取消：仍然按取消返回，不能报成 get-data 源故障。
func TestPrepareCancellationDuringProbeIsCancelled(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		cancel()
		return nil, errors.New("probe aborted while the command was cancelled")
	})
	_, err := h.entry.Prepare(ctx, options(t, "example.test", 1, 30*time.Second))
	if failure := protocol.FromError(err); failure == nil || failure.Code != protocol.CodeCancelled {
		t.Fatalf("error = %v, want %s", err, protocol.CodeCancelled)
	}
}

// TestPreparePropagatesAdmissionFailures 覆盖准入失败原样上浮（不发明第二份健康定义）。
func TestPreparePropagatesAdmissionFailures(t *testing.T) {
	t.Run("not running", func(t *testing.T) {
		h := newHarness(t, stoppedState())
		_, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
		if failure := protocol.FromError(err); failure == nil || failure.Code != session.CodeNotRunning {
			t.Fatalf("error = %v, want %s", err, session.CodeNotRunning)
		}
	})
	t.Run("unhealthy", func(t *testing.T) {
		h := newHarness(t, runningState(fixtureIncarnation))
		healthErr := protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY",
			"Running session failed the full ensure-running probe", nil)
		h.session.setHealthErr(healthErr)
		_, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
		if failure := protocol.FromError(err); failure == nil || failure.Code != "SESSION_RUNNING_UNHEALTHY" {
			t.Fatalf("error = %v, want SESSION_RUNNING_UNHEALTHY", err)
		}
	})
	t.Run("missing identity evidence", func(t *testing.T) {
		state := runningState(fixtureIncarnation)
		state.CurrentRun.IdentityNonce = ""
		h := newHarness(t, state)
		_, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
		if failure := protocol.FromError(err); failure == nil || failure.Code != protocol.CodeInternal {
			t.Fatalf("error = %v, want %s", err, protocol.CodeInternal)
		}
	})
	t.Run("missing starting point identity", func(t *testing.T) {
		h := newHarness(t, runningState(fixtureIncarnation))
		h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
			return &getdata.Response{Kind: getdata.KindEndProbe}, nil
		})
		_, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
		if failure := protocol.FromError(err); failure == nil ||
			failure.Code != getdata.ReasonResponseInvalid.Code() {
			t.Fatalf("error = %v, want %s", err, getdata.ReasonResponseInvalid.Code())
		}
	})
}

// TestPrepareRequiresCompiledFilter 覆盖必填输入缺失：观察没有过滤式就是装配 bug。
func TestPrepareRequiresCompiledFilter(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	_, err := h.entry.Prepare(context.Background(), Options{Count: 1, Timeout: time.Second})
	if failure := protocol.FromError(err); failure == nil || failure.Code != protocol.CodeInternal {
		t.Fatalf("error = %v, want %s", err, protocol.CodeInternal)
	}
}

// TestPrepareRejectsInvalidObservationOptions 覆盖状态机输入非法（命令层漏校验）时的稳定内部错误。
func TestPrepareRejectsInvalidObservationOptions(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	_, err := h.entry.Prepare(context.Background(), options(t, "example.test", 0, 30*time.Second))
	if failure := protocol.FromError(err); failure == nil || failure.Code != protocol.CodeInternal {
		t.Fatalf("error = %v, want %s", err, protocol.CodeInternal)
	}
}
