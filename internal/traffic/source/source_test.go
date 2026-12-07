package source

import (
	"context"
	"errors"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
)

// requireCode 断言 err 是带指定 code 的协议错误。
func requireCode(t *testing.T, err error, code string) *protocol.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", code)
	}
	typed := protocol.FromError(err)
	if typed == nil {
		t.Fatalf("error is not a protocol error: %v", err)
	}
	if typed.Code != code {
		t.Fatalf("code = %s, want %s (%v)", typed.Code, code, err)
	}
	return typed
}

// TestNewRequiresEveryDependency 覆盖装配校验：源层不提供隐式默认实现。
func TestNewRequiresEveryDependency(t *testing.T) {
	base := Deps{
		Targets: &fakeTargets{state: runningFixture(fixtureIncarnation, 600)},
		States:  &fakeStates{state: runningFixture(fixtureIncarnation, 600)},
		Runtime: &fakeRuntime{},
		GetData: func(int) (GetData, error) { return &fakeGetData{}, nil },
	}
	if _, err := New(base); err != nil {
		t.Fatalf("New: %v", err)
	}
	for name, mutate := range map[string]func(*Deps){
		"targets": func(d *Deps) { d.Targets = nil },
		"states":  func(d *Deps) { d.States = nil },
		"runtime": func(d *Deps) { d.Runtime = nil },
		"getdata": func(d *Deps) { d.GetData = nil },
	} {
		deps := base
		mutate(&deps)
		if _, err := New(deps); err == nil {
			t.Fatalf("%s: missing dependency was accepted", name)
		}
	}
	// Clock 与 Limits 有默认值，但必须在构造后真正补齐，而不是只补在内部副本上。
	reader, err := New(base)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if reader.deps.Clock == nil || reader.deps.Limits.PageSize <= 0 || reader.deps.Limits.Capture.BodyBytesPerSide <= 0 {
		t.Fatalf("defaults not applied: %+v", reader.deps)
	}
}

// TestAdmitRequiresRunningSession 覆盖非 running 的准入：直接 SESSION_NOT_RUNNING，不探测 Whistle。
func TestAdmitRequiresRunningSession(t *testing.T) {
	runtime := &fakeRuntime{}
	reader := newReader(t, &fakeTargets{state: stoppedFixture()}, &fakeStates{state: stoppedFixture()},
		runtime, &fakeGetData{t: t}, Limits{})
	_, err := reader.Admit(context.Background())
	typed := requireCode(t, err, CodeSessionNotRunning)
	if typed.Details["lifecycle"] != string(session.StatusStopped) {
		t.Fatalf("details = %v", typed.Details)
	}
	if runtime.counted() != 0 {
		t.Fatalf("health probe ran for a stopped session: %d", runtime.counted())
	}
}

// TestAdmitPropagatesTargetError 覆盖目标解析失败（例如 SESSION_TARGET_REQUIRED）原样透传。
func TestAdmitPropagatesTargetError(t *testing.T) {
	targetErr := protocol.NewError(protocol.CategoryOperational, session.CodeTargetRequired,
		"No session target", nil)
	reader := newReader(t, &fakeTargets{err: targetErr}, &fakeStates{}, &fakeRuntime{}, &fakeGetData{t: t}, Limits{})
	_, err := reader.Admit(context.Background())
	if !errors.Is(err, error(targetErr)) && protocol.FromError(err).Code != session.CodeTargetRequired {
		t.Fatalf("error = %v", err)
	}
}

// TestAdmitPropagatesHealthFailure 覆盖健康探测失败：错误原样返回，不降级成“可读”。
func TestAdmitPropagatesHealthFailure(t *testing.T) {
	unhealthy := protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY",
		"Session is not healthy", nil)
	runtime := &fakeRuntime{err: unhealthy}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, runtime, &fakeGetData{t: t}, Limits{})
	_, err := reader.Admit(context.Background())
	requireCode(t, err, "SESSION_RUNNING_UNHEALTHY")
	if runtime.counted() != 1 {
		t.Fatalf("health probes = %d, want 1", runtime.counted())
	}
}

// TestAdmitMissingState 覆盖目标在探测后消失。
func TestAdmitMissingState(t *testing.T) {
	state := runningFixture(fixtureIncarnation, 600)
	states := &fakeStates{state: state}
	states.hook = func(read int, current session.State) session.State {
		if read == 1 {
			return nil
		}
		return current
	}
	reader := newReader(t, &fakeTargets{state: state}, states, &fakeRuntime{}, &fakeGetData{t: t}, Limits{})
	_, err := reader.Admit(context.Background())
	requireCode(t, err, session.CodeNotFound)
}

// TestAdmitRetriesOnceAfterGenerationChange 覆盖探测期间换代后的有界重试。
func TestAdmitRetriesOnceAfterGenerationChange(t *testing.T) {
	first := runningFixture(fixtureIncarnation, 600)
	second := runningFixture(fixtureNextEpoch, 600)
	states := &fakeStates{state: first}
	states.hook = func(read int, current session.State) session.State {
		if read == 1 {
			// 模拟“探测期间 Session 被重启”：之后的所有读取都看到 B 代。
			states.set(second)
			return second
		}
		return current
	}
	runtime := &fakeRuntime{}
	reader := newReader(t, &fakeTargets{state: first}, states, runtime, &fakeGetData{t: t}, Limits{})
	run, err := reader.Admit(context.Background())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if run.Incarnation != fixtureNextEpoch {
		t.Fatalf("incarnation = %s, want %s", run.Incarnation, fixtureNextEpoch)
	}
	if runtime.counted() != 2 {
		t.Fatalf("health probes = %d, want 2", runtime.counted())
	}
}

// TestAdmitFailsWhenGenerationKeepsChanging 覆盖换代不稳定：不允许拿 A 代健康结论读 B 代缓存。
func TestAdmitFailsWhenGenerationKeepsChanging(t *testing.T) {
	first := runningFixture(fixtureIncarnation, 600)
	states := &fakeStates{state: first}
	states.hook = func(read int, current session.State) session.State {
		switch read {
		case 1:
			return runningFixture(fixtureNextEpoch, 600)
		case 3:
			return runningFixture("44444444-4444-4444-8444-444444444444", 600)
		default:
			return current
		}
	}
	reader := newReader(t, &fakeTargets{state: first}, states, &fakeRuntime{}, &fakeGetData{t: t}, Limits{})
	_, err := reader.Admit(context.Background())
	typed := requireCode(t, err, CodeSessionChanged)
	if typed.Details["sessionId"] != fixtureSessionID {
		t.Fatalf("details = %v", typed.Details)
	}
}

// TestAdmitUsesFrozenRequestCacheSize 覆盖页数预算的输入来自冻结配置。
func TestAdmitUsesFrozenRequestCacheSize(t *testing.T) {
	state := runningFixture(fixtureIncarnation, 3000)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{},
		&fakeGetData{t: t}, Limits{})
	run, err := reader.Admit(context.Background())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if run.ReqCacheSize != 3000 || run.Port != fixturePort || run.SessionID != fixtureSessionID {
		t.Fatalf("run = %+v", run)
	}
	// 旧 state 没有冻结值：退回 Whistle 的最小 cache size，而不是 0 页预算。
	legacy := runningFixture(fixtureIncarnation, 0)
	reader = newReader(t, &fakeTargets{state: legacy}, &fakeStates{state: legacy}, &fakeRuntime{},
		&fakeGetData{t: t}, Limits{})
	run, err = reader.Admit(context.Background())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if run.ReqCacheSize != session.MinRequestCacheSize {
		t.Fatalf("reqCacheSize = %d, want %d", run.ReqCacheSize, session.MinRequestCacheSize)
	}
}

// TestScanRequiresControlPort 覆盖 durable 身份不可信（没有控制端口）：不退回默认端口。
func TestScanRequiresControlPort(t *testing.T) {
	state := runningFixture(fixtureIncarnation, 600)
	state.CurrentRun.Proxy.Port = 0
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{},
		&fakeGetData{t: t}, Limits{})
	_, err := reader.Scan(context.Background(), ScanOptions{Visit: func(capture.Capture) error { return nil }})
	requireCode(t, err, protocol.CodeInternal)
}

// TestRecordBudgetFollowsFrozenCacheSize 覆盖记录数上限公式。
//
// 上限 = 3 × reqCacheSize + PageBudgetMargin × PageSize：与页的实际大小无关，估算把页压小不会让
// 正常扫描触顶（余量按配置页大小折算成记录数，默认 10 页 × 100 条 = 1000 条）。
func TestRecordBudgetFollowsFrozenCacheSize(t *testing.T) {
	state := runningFixture(fixtureIncarnation, 3000)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{},
		&fakeGetData{t: t}, Limits{})
	if got := reader.recordBudget(3000); got != 10000 {
		t.Fatalf("recordBudget(3000) = %d, want 10000", got)
	}
	if got := reader.recordBudget(600); got != 2800 {
		t.Fatalf("recordBudget(600) = %d, want 2800", got)
	}
	// 小于 Whistle 最小值时按最小值算：3 × 600 + 10 × 100。
	if got := reader.recordBudget(0); got != 2800 {
		t.Fatalf("recordBudget(0) = %d, want 2800 (Whistle minimum)", got)
	}
	// 配置页大小参与余量折算：页大小 2 时余量只有 20 条，预算随之收紧。
	smallPages := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{},
		&fakeGetData{t: t}, Limits{PageSize: 2})
	if got := smallPages.recordBudget(600); got != 1820 {
		t.Fatalf("recordBudget(600) with pageSize=2 = %d, want 1820", got)
	}
}

// TestValidateTrafficID 覆盖 traffic-id 的形状规则（与 getdata 的 ID 校验一致）。
func TestValidateTrafficID(t *testing.T) {
	if got, err := ValidateTrafficID("1780000000000-123"); err != nil || got != "1780000000000-123" {
		t.Fatalf("valid id rejected: %q, %v", got, err)
	}
	long := make([]byte, MaxTrafficIDBytes+1)
	for index := range long {
		long[index] = 'a'
	}
	cases := map[string]string{
		"empty":             "",
		"size-limit":        string(long),
		"leading-dash":      "-1",
		"comma":             "a,b",
		"control-character": "a\x01b",
		"invalid-utf8":      "a\xffb",
	}
	for reason, raw := range cases {
		_, err := ValidateTrafficID(raw)
		typed := requireCode(t, err, protocol.CodeArgumentInvalid)
		if typed.Details["reason"] != reason {
			t.Fatalf("%s: details = %v", reason, typed.Details)
		}
		if typed.Details["maximumBytes"] != MaxTrafficIDBytes {
			t.Fatalf("%s: maximumBytes = %v", reason, typed.Details["maximumBytes"])
		}
	}
	// 恰好 128 B 是允许的。
	exact := make([]byte, MaxTrafficIDBytes)
	for index := range exact {
		exact[index] = 'a'
	}
	if _, err := ValidateTrafficID(string(exact)); err != nil {
		t.Fatalf("max-size id rejected: %v", err)
	}
}

// TestBuildCoverageOrder 覆盖 coverage 的闭合原因集合与固定顺序。
func TestBuildCoverageOrder(t *testing.T) {
	cases := []struct {
		name       string
		input      coverageInput
		continuity Continuity
		reasons    []string
	}{
		{name: "clean", input: coverageInput{}, continuity: ContinuityUnknown,
			reasons: []string{ReasonNoEvictionLedger}},
		{name: "cursor missing", input: coverageInput{cursorMissing: true}, continuity: ContinuityKnownGap,
			reasons: []string{ReasonNoEvictionLedger, ReasonCursorMissingDuringScan}},
		{name: "budget", input: coverageInput{budgetHit: true}, continuity: ContinuityKnownGap,
			reasons: []string{ReasonNoEvictionLedger, ReasonScanPageBudget}},
		{name: "both", input: coverageInput{cursorMissing: true, budgetHit: true}, continuity: ContinuityKnownGap,
			reasons: []string{ReasonNoEvictionLedger, ReasonCursorMissingDuringScan, ReasonScanPageBudget}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			coverage := buildCoverage(testCase.input)
			if coverage.Scope != ScopeRetainedCache || coverage.Continuity != testCase.continuity {
				t.Fatalf("coverage = %+v", coverage)
			}
			if len(coverage.ReasonCodes) != len(testCase.reasons) {
				t.Fatalf("reasons = %v, want %v", coverage.ReasonCodes, testCase.reasons)
			}
			for index, reason := range testCase.reasons {
				if coverage.ReasonCodes[index] != reason {
					t.Fatalf("reasons = %v, want %v", coverage.ReasonCodes, testCase.reasons)
				}
			}
		})
	}
}
