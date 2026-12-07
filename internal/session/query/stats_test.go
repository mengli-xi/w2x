package query

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/observers"
	"w2x/internal/whistle/proc"
)

// 观察者状态夹具用的固定身份。它们与 harness 的 seedPID 分开，避免把 Whistle 主进程与观察者混在一起。
const (
	// statsSampledAt 是 harness 固定时钟的 canonical 时间串。
	statsSampledAt = "2026-11-20T10:00:00.000Z"
	// testSessionUUID 是 JSON 形状用例使用的占位 UUID。
	testSessionUUID  = "70000000-0000-4000-8000-0000000000f1"
	observerPIDAlive = 5001
	observerPIDGone  = 5002
	observerTokenA   = "linux-proc-v1:11111111-1111-1111-1111-111111111111:11"
	observerTokenB   = "linux-proc-v1:11111111-1111-1111-1111-111111111111:12"
)

// fakeSampler 返回脚本化的进程表 snapshot。
type fakeSampler struct {
	mu      sync.Mutex
	samples [][]proc.ProcessRow
	err     error
	calls   int
}

// Sample 依次返回脚本化的快照；用完后重复最后一份。
func (f *fakeSampler) Sample(context.Context) ([]proc.ProcessRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	index := f.calls
	f.calls++
	if len(f.samples) == 0 {
		return nil, nil
	}
	if index >= len(f.samples) {
		index = len(f.samples) - 1
	}
	return f.samples[index], nil
}

// callCount 返回采样次数。
func (f *fakeSampler) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// controllableIdentity 是按 PID 脚本化的进程身份端口。
type controllableIdentity struct {
	mu           sync.Mutex
	observations map[int]process.Observation
}

// Observe 返回脚本化 observation；未登记的 PID 视为 missing。
func (c *controllableIdentity) Observe(pid int) process.Observation {
	c.mu.Lock()
	defer c.mu.Unlock()
	observation, present := c.observations[pid]
	if !present {
		return process.Missing()
	}
	return observation
}

// set 更新一个 PID 的 observation。
func (c *controllableIdentity) set(pid int, observation process.Observation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observations[pid] = observation
}

// Compare 用与生产实现相同的 token 语义比较。
func (c *controllableIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	switch observation.Status {
	case process.StatusLive:
	case process.StatusMissing:
		return process.Comparison{Status: process.ComparisonMissing}
	default:
		return process.Comparison{Status: process.ComparisonUnknown, Reason: observation.Reason}
	}
	if expected == observation.ProcessStartID {
		return process.Comparison{Status: process.ComparisonSame}
	}
	return process.Comparison{Status: process.ComparisonReused}
}

// statsOptions 构造 stats 用例的可控依赖。
type statsOptions struct {
	identity  *controllableIdentity
	sampler   *fakeSampler
	window    time.Duration
	sleepCall *time.Duration
}

// newStatsUseCase 构造注入了 stats 依赖的用例。
func (h *harness) newStatsUseCase(options statsOptions) *UseCase {
	h.t.Helper()
	window := options.window
	if window <= 0 {
		window = 100 * time.Millisecond
	}
	sleep := func(ctx context.Context, d time.Duration) error {
		if options.sleepCall != nil {
			*options.sleepCall = d
		}
		return nil
	}
	return h.useCaseWith(&fakeProver{}, useCaseOptions{
		Identity:  options.identity,
		Processes: options.sampler,
		Sleep:     sleep,
		Limits:    Limits{StatsCPUWindow: window},
	})
}

// observerFile 用生产 Writer 写一份观察者状态文件。
//
// 它走真实写入路径（fence + 原子写 + 4 KiB 校验），因此 stats 读到的形状与 `traffic wait` 写出的
// 完全一致；测试只替换可控的进程身份与自身资源采集。
func (h *harness) observerFile(
	state *session.RunningState,
	identity process.Identity,
	pid int,
	observedID string,
	counters observers.Counters,
) *observers.Writer {
	h.t.Helper()
	writer, err := observers.Register(observers.Options{
		Paths:         h.paths,
		State:         h.repo,
		Identity:      identity,
		PID:           pid,
		SessionID:     state.ID,
		Incarnation:   state.CurrentRun.IncarnationID,
		Command:       observers.CommandTrafficWait,
		ObservationID: observedID,
		WriteInterval: time.Hour,
		SelfMetrics:   func() observers.Self { return observers.Self{} },
	})
	if err != nil {
		h.t.Fatalf("observers.Register: %v", err)
	}
	h.t.Cleanup(func() { _ = writer.Close() })
	if err := writer.Update(counters); err != nil {
		h.t.Fatalf("observers.Update: %v", err)
	}
	if err := writer.SetPhase(observers.PhaseObserving); err != nil {
		h.t.Fatalf("observers.SetPhase: %v", err)
	}
	return writer
}

// statsInput 用显式 selector 构造输入。
//
// 用例不依赖 W2X_SESSION 或 workspace attachment：目标解析本身由 status/list 的用例覆盖。
func statsInput(sessionID string) StatsInput { return StatsInput{Session: &sessionID} }

// TestStatsReportsWhistleAndObservers 覆盖 stats 的完整成功输出形状。
func TestStatsReportsWhistleAndObservers(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats")
	identity := &controllableIdentity{observations: map[int]process.Observation{
		observerPIDAlive: process.Live(observerTokenA, process.PrecisionTick),
		observerPIDGone:  process.Live(observerTokenB, process.PrecisionTick),
	}}
	// 主进程两次采样的累计 CPU 从 100 ms 涨到 250 ms，另有 1 个 pfork 子进程。
	root := func(cpuMs int64) proc.ProcessRow {
		return proc.ProcessRow{PID: seedPID, PPID: 1, RSSBytes: 52 * 1024, CPUTimeMs: cpuMs}
	}
	child := proc.ProcessRow{PID: seedPID + 10, PPID: seedPID, CPUTimeMs: 5}
	sampler := &fakeSampler{samples: [][]proc.ProcessRow{
		{root(100), child},
		{root(250), child},
	}}
	h.observerFile(running, identity, observerPIDAlive, "70000000-0000-4000-8000-0000000000a1",
		observers.Counters{Polls: 4, BytesRead: 8192, DecodeMs: 6, EvalMs: 5, Candidates: 2, Targets: 1, Delivered: 1})
	h.observerFile(running, identity, observerPIDGone, "70000000-0000-4000-8000-0000000000a2",
		observers.Counters{Polls: 99, BytesRead: 1000})
	// 观察者进程退出：文件还在，liveness 必须变成 gone。
	identity.set(observerPIDGone, process.Missing())

	var slept time.Duration
	useCase := h.newStatsUseCase(statsOptions{identity: identity, sampler: sampler, window: 100 * time.Millisecond,
		sleepCall: &slept})
	result, err := useCase.Stats(context.Background(), statsInput(running.ID))
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("unexpected warnings when main pid is present: %+v", result.Warnings)
	}
	data := result.Data
	if data.Session.ID != running.ID || data.Session.Name != running.Name ||
		data.Session.Incarnation != running.CurrentRun.IncarnationID {
		t.Fatalf("session = %+v", data.Session)
	}
	if data.SampledAt != statsSampledAt {
		t.Fatalf("sampledAt = %s", data.SampledAt)
	}
	if data.Whistle.PID != seedPID || data.Whistle.ProcessCount != 2 {
		t.Fatalf("whistle = %+v", data.Whistle)
	}
	if data.Whistle.CPU.WindowMs != 100 {
		t.Fatalf("windowMs = %d", data.Whistle.CPU.WindowMs)
	}
	if data.Whistle.CPU.CumulativeMs == nil || *data.Whistle.CPU.CumulativeMs != 250 {
		t.Fatalf("cumulativeMs = %v", data.Whistle.CPU.CumulativeMs)
	}
	if data.Whistle.CPU.Percent == nil || *data.Whistle.CPU.Percent != 150 {
		t.Fatalf("percent = %v, want 150 (150 ms over a 100 ms window)", data.Whistle.CPU.Percent)
	}
	if data.Whistle.RSSBytes == nil || *data.Whistle.RSSBytes != 52*1024 {
		t.Fatalf("rss = %v", data.Whistle.RSSBytes)
	}
	if slept != 100*time.Millisecond {
		t.Fatalf("sleep window = %v", slept)
	}
	if sampler.callCount() != 2 {
		t.Fatalf("sampler calls = %d", sampler.callCount())
	}
	if len(data.Observers) != 2 {
		t.Fatalf("observers = %+v", data.Observers)
	}
	alive, gone := data.Observers[0], data.Observers[1]
	if alive.Status != string(observers.StatusAlive) || alive.Observation == nil ||
		alive.Observation.Counters.Polls != 4 || alive.Observation.Counters.Delivered != 1 {
		t.Fatalf("alive observer = %+v", alive)
	}
	if gone.Status != string(observers.StatusGone) || gone.Reason != string(observers.ReasonProcessMissing) {
		t.Fatalf("gone observer = %+v", gone)
	}
	totals := data.Totals
	if totals.AliveObservers != 1 || totals.GoneObservers != 1 || totals.CorruptObservers != 0 {
		t.Fatalf("totals = %+v", totals)
	}
	// totals 只汇总 alive：gone 的 counters 不能混进来。
	if totals.Polls != 4 || totals.BytesRead != 8192 || totals.Delivered != 1 {
		t.Fatalf("totals counters = %+v", totals)
	}
}

// TestStatsCorruptObserverFile 覆盖损坏文件的报告（不跳过也不删除）。
func TestStatsCorruptObserverFile(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats-corrupt")
	identity := &controllableIdentity{observations: map[int]process.Observation{
		observerPIDAlive: process.Live(observerTokenA, process.PrecisionTick),
	}}
	h.observerFile(running, identity, observerPIDAlive, "70000000-0000-4000-8000-0000000000b1",
		observers.Counters{Polls: 1})
	directory, err := h.paths.ObserversDirectory(running.ID)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	broken := filepath.Join(directory, "70000000-0000-4000-8000-0000000000b2.json")
	// 未知字段：严格解码拒绝，按 corrupt 报告。
	if err := os.WriteFile(broken, []byte(`{"schemaVersion":1,"junk":1}`), 0o600); err != nil {
		t.Fatalf("write broken: %v", err)
	}
	sampler := &fakeSampler{samples: [][]proc.ProcessRow{{
		{PID: seedPID, PPID: 1, RSSBytes: 1024, CPUTimeMs: 1},
	}}}
	data, err := h.newStatsUseCase(statsOptions{identity: identity, sampler: sampler}).
		Stats(context.Background(), statsInput(running.ID))
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	var corrupt *StatsObserver
	for index := range data.Data.Observers {
		if data.Data.Observers[index].Status == string(observers.StatusCorrupt) {
			corrupt = &data.Data.Observers[index]
		}
	}
	if corrupt == nil || corrupt.Reason != string(observers.ReasonDocumentInvalid) {
		t.Fatalf("corrupt observer = %+v", data.Data.Observers)
	}
	if data.Data.Totals.CorruptObservers != 1 {
		t.Fatalf("totals = %+v", data.Data.Totals)
	}
	// 只读：损坏文件必须原地保留。
	if _, err := os.Lstat(broken); err != nil {
		t.Fatalf("corrupt file must be kept: %v", err)
	}
}

// TestStatsRequiresRunningSession 覆盖非 running 生命周期的稳定错误码。
func TestStatsRequiresRunningSession(t *testing.T) {
	cases := []struct {
		name  string
		state func(h *harness) session.State
		code  string
	}{
		{"stopped", func(h *harness) session.State { return h.stopped("stats-stopped") }, CodeNotRunning},
		{"starting", func(h *harness) session.State { return h.starting("stats-starting") }, CodeBusy},
		{"recovering", func(h *harness) session.State { return h.recovering("stats-recovering") }, CodeNeedsRecovery},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t)
			state := testCase.state(h)
			selector := state.Identity().ID
			_, err := h.newStatsUseCase(statsOptions{sampler: &fakeSampler{}}).
				Stats(context.Background(), StatsInput{Session: &selector})
			requireStatsCode(t, err, testCase.code)
		})
	}
}

// TestStatsFailsWhenProcessTableUnavailable 覆盖进程表不可用：报失败，不伪造 0 进程。
func TestStatsFailsWhenProcessTableUnavailable(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats-no-ps")
	sampler := &fakeSampler{err: errors.New("ps: operation not permitted")}
	_, err := h.newStatsUseCase(statsOptions{sampler: sampler}).Stats(context.Background(), statsInput(running.ID))
	requireStatsCode(t, err, CodeStatsUnavailable)
	if details := requireDetails(t, err)["reasonCode"]; details != "PROCESS_TABLE_UNAVAILABLE" {
		t.Fatalf("reasonCode = %v", details)
	}
}

// TestStatsReportsMissingRootProcess 覆盖主进程已不在进程表里。
func TestStatsReportsMissingRootProcess(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats-root-gone")
	sampler := &fakeSampler{samples: [][]proc.ProcessRow{{{PID: 1, PPID: 0, CPUTimeMs: 9}}}}
	data, err := h.newStatsUseCase(statsOptions{sampler: sampler}).Stats(context.Background(), statsInput(running.ID))
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if data.Data.Whistle.ProcessCount != 0 {
		t.Fatalf("processCount = %d", data.Data.Whistle.ProcessCount)
	}
	if data.Data.Whistle.CPU.CumulativeMs != nil || data.Data.Whistle.CPU.Percent != nil ||
		data.Data.Whistle.RSSBytes != nil {
		t.Fatalf("missing root must not report zero cost: %+v", data.Data.Whistle)
	}
	if len(data.Warnings) != 1 {
		t.Fatalf("warnings = %+v, want 1", data.Warnings)
	}
	warning := data.Warnings[0]
	if warning.Code != CodeWhistlePIDNotFound {
		t.Fatalf("warning code = %q, want %q", warning.Code, CodeWhistlePIDNotFound)
	}
	if warning.Details["sessionId"] != running.ID || warning.Details["pid"] != seedPID {
		t.Fatalf("warning details = %+v", warning.Details)
	}
	for _, want := range []string{"process table", "session start", "session kill"} {
		if !strings.Contains(warning.Message, want) {
			t.Fatalf("warning message %q is missing %q", warning.Message, want)
		}
	}
	for _, forbidden := range []string{"stopped", "broken", "reused"} {
		if strings.Contains(strings.ToLower(warning.Message), forbidden) {
			t.Fatalf("warning message must not claim %q: %q", forbidden, warning.Message)
		}
	}
}

// TestStatsDoesNotWarnOrClaimReuseWhenPIDPresentInSecondSample 覆盖 PID 仍在进程表里（即使累计 CPU 回退）不发缺失警告。
func TestStatsDoesNotWarnOrClaimReuseWhenPIDPresentInSecondSample(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats-pid-present")
	sampler := &fakeSampler{samples: [][]proc.ProcessRow{
		{{PID: seedPID, PPID: 1, RSSBytes: 1024, CPUTimeMs: 500}},
		{{PID: seedPID, PPID: 1, RSSBytes: 1024, CPUTimeMs: 10}},
	}}
	result, err := h.newStatsUseCase(statsOptions{sampler: sampler}).Stats(context.Background(), statsInput(running.ID))
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if result.Data.Whistle.ProcessCount != 1 || result.Data.Whistle.CPU.Percent != nil {
		t.Fatalf("whistle = %+v", result.Data.Whistle)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("stats must not warn or claim PID reuse when PID is present: %+v", result.Warnings)
	}
}

// TestStatsFailsOnUnsafeObserverDirectory 覆盖观察者目录被换成符号链接。
func TestStatsFailsOnUnsafeObserverDirectory(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats-unsafe-dir")
	if err := os.MkdirAll(h.paths.ObserversRoot(), 0o700); err != nil {
		t.Fatalf("mkdir observers: %v", err)
	}
	directory, err := h.paths.ObserversDirectory(running.ID)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.Symlink(t.TempDir(), directory); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	sampler := &fakeSampler{samples: [][]proc.ProcessRow{{
		{PID: seedPID, PPID: 1, RSSBytes: 1024, CPUTimeMs: 1},
	}}}
	_, statsErr := h.newStatsUseCase(statsOptions{sampler: sampler}).Stats(context.Background(), statsInput(running.ID))
	requireStatsCode(t, statsErr, CodeStatsUnavailable)
	if reason := requireDetails(t, statsErr)["reasonCode"]; reason != "OBSERVERS_DIRECTORY_INVALID" {
		t.Fatalf("reasonCode = %v", reason)
	}
}

// TestStatsCancelledDuringWindow 覆盖 CPU 窗口等待被取消。
func TestStatsCancelledDuringWindow(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats-cancel")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	useCase := h.useCaseWith(&fakeProver{}, useCaseOptions{
		Processes: &fakeSampler{samples: [][]proc.ProcessRow{{{PID: seedPID, PPID: 1}}}},
		Sleep: func(ctx context.Context, _ time.Duration) error {
			return ctx.Err()
		},
	})
	_, err := useCase.Stats(ctx, statsInput(running.ID))
	requireStatsCode(t, err, protocol.CodeCancelled)
}

// TestStatsUsesDefaultProcessSampler 覆盖“零值时补生产采样端口”的默认分支。
//
// 它证明 `New` 补的默认值不是只补在内部副本上：调用链真的走到了采样端口。受限沙箱里 `/bin/ps`
// 不可执行时该端口必然失败，这仍然是“默认端口被调用”的证据；宿主机上则会成功。
func TestStatsUsesDefaultProcessSampler(t *testing.T) {
	h := newHarness(t)
	running, _ := h.running("stats-default-sampler")
	useCase := h.useCaseWith(&fakeProver{}, useCaseOptions{
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	_, err := useCase.Stats(context.Background(), statsInput(running.ID))
	if err == nil {
		return
	}
	requireStatsCode(t, err, CodeStatsUnavailable)
	if reason := requireDetails(t, err)["reasonCode"]; reason != "PROCESS_TABLE_UNAVAILABLE" {
		t.Fatalf("reasonCode = %v", reason)
	}
}

// TestRenderStatsText 覆盖 text 形状：null 写成 unknown，gone/corrupt 带原因。
func TestRenderStatsText(t *testing.T) {
	windowMs := int64(1000)
	percent := 0.45
	data := StatsData{
		Session:   StatsSession{ID: "70000000-0000-4000-8000-000000000001", Name: "ios-login", Incarnation: seedStartID},
		SampledAt: statsSampledAt,
		Whistle: StatsWhistle{
			PID: 4242, ProcessCount: 3,
			CPU:      StatsCPU{CumulativeMs: ptrInt64(230), Percent: &percent, WindowMs: windowMs},
			RSSBytes: ptrInt64(184320),
		},
		Observers: []StatsObserver{
			{ObservationID: "70000000-0000-4000-8000-0000000000a1", Status: string(observers.StatusAlive),
				Observation: &observers.State{
					Command: observers.CommandTrafficWait, Phase: observers.PhaseObserving,
					Counters: observers.Counters{Polls: 12, BytesRead: 21240, Delivered: 1},
				}},
			{ObservationID: "70000000-0000-4000-8000-0000000000a2", Status: string(observers.StatusGone),
				Reason: string(observers.ReasonProcessMissing)},
			{Status: string(observers.StatusCorrupt), Reason: string(observers.ReasonFileNameInvalid)},
		},
		Totals: StatsTotals{AliveObservers: 1, GoneObservers: 1, CorruptObservers: 1, Polls: 12, BytesRead: 21240, Delivered: 1},
	}
	text := RenderStats(data)
	for _, expected := range []string{
		"Session: ios-login (70000000-0000-4000-8000-000000000001)",
		"Whistle: pid 4242, 3 processes, CPU 230 ms (0.45% of one core), RSS 184320 bytes",
		"CPU window: 1000 ms",
		"Observers: 1 alive, 1 gone, 1 corrupt",
		"phase=observing",
		"PROCESS_MISSING",
		"<invalid-file-name>",
		"Totals (alive only): polls=12",
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("text is missing %q:\n%s", expected, text)
		}
	}
	// 取不到的字段渲染成 unknown，而不是 0。
	unknown := RenderStats(StatsData{Whistle: StatsWhistle{CPU: StatsCPU{}}}, protocol.Warning{
		Code:    CodeWhistlePIDNotFound,
		Message: "The Whistle main PID recorded in session state is not in the process table.",
	})
	if !strings.Contains(unknown, "CPU unknown (unknown), RSS unknown") {
		t.Fatalf("null fields must render as unknown:\n%s", unknown)
	}
	if !strings.Contains(unknown, "Warning [SESSION_WHISTLE_PID_NOT_FOUND]: The Whistle main PID recorded in session state is not in the process table.") {
		t.Fatalf("warning line missing in text output:\n%s", unknown)
	}
}

// TestStatsRejectsCorruptPath 覆盖非法 selector 不进入采样。
func TestStatsRejectsCorruptPath(t *testing.T) {
	h := newHarness(t)
	sampler := &fakeSampler{err: errors.New("must not be called")}
	bad := "NOT A SELECTOR"
	_, err := h.newStatsUseCase(statsOptions{sampler: sampler}).Stats(context.Background(), StatsInput{Session: &bad})
	requireStatsCode(t, err, session.CodeSelectorInvalid)
	if sampler.callCount() != 0 {
		t.Fatalf("sampler must not be called for an invalid selector")
	}
}

// ptrInt64 返回 int64 指针。
func ptrInt64(value int64) *int64 { return &value }

// requireStatsCode 断言错误码。
//
// 与 status_test 的 requireCode 分开：这里需要断言具体码，而不是只断言“有错误”。
func requireStatsCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", want)
	}
	if got := protocol.FromError(err).Code; got != want {
		t.Fatalf("code = %s, want %s (err=%v)", got, want, err)
	}
}

// requireDetails 返回错误的 details。
func requireDetails(t *testing.T, err error) protocol.Object {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error with details")
	}
	return protocol.FromError(err).Details
}

// TestStatsJSONShape 锁定 JSON 字段名、null 表示与省略规则。
func TestStatsJSONShape(t *testing.T) {
	percent := 0.45
	data := StatsData{
		Session:   StatsSession{ID: testSessionUUID, Name: "ios-login", Incarnation: seedStartID},
		SampledAt: statsSampledAt,
		Whistle: StatsWhistle{
			PID: 4242, ProcessCount: 3,
			CPU:      StatsCPU{CumulativeMs: ptrInt64(230), Percent: &percent, WindowMs: 1000},
			RSSBytes: ptrInt64(1024),
		},
		Observers: []StatsObserver{
			{ObservationID: testSessionUUID, Status: "gone", Reason: "PROCESS_MISSING"},
		},
		Totals: StatsTotals{GoneObservers: 1},
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, expected := range []string{
		`"sampledAt":"` + statsSampledAt + `"`,
		`"incarnation":"` + seedStartID + `"`,
		`"processCount":3`,
		`"cumulativeMs":230`,
		`"percent":0.45`,
		`"windowMs":1000`,
		`"rssBytes":1024`,
		`"status":"gone"`,
		`"reason":"PROCESS_MISSING"`,
		`"aliveObservers":0`,
		`"goneObservers":1`,
	} {
		if !strings.Contains(string(encoded), expected) {
			t.Fatalf("json is missing %s:\n%s", expected, encoded)
		}
	}
	// corrupt/gone 条目没有内容时不输出 observation 键，避免 Agent 把空对象当成文件内容。
	if strings.Contains(string(encoded), `"observation":`) {
		t.Fatalf("entries without content must omit the observation key:\n%s", encoded)
	}
	// 取不到的主进程资源写 null，不能写 0 冒充测量值。
	encoded, err = json.Marshal(StatsData{Whistle: StatsWhistle{PID: 4242, CPU: StatsCPU{WindowMs: 1000}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, expected := range []string{`"cumulativeMs":null`, `"percent":null`, `"rssBytes":null`} {
		if !strings.Contains(string(encoded), expected) {
			t.Fatalf("json is missing %s:\n%s", expected, encoded)
		}
	}
}
