package traffic

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/cli"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/observers"
	"w2x/internal/storage"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
	"w2x/internal/traffic/wait"
)

// 本文件是 `traffic wait` 命令层的单测夹具与用例。
//
// 全部假依赖只实现命令层声明的接口：观察入口、观察本身、观察者状态文件写入端都可以替换，因此用例
// 完全离线（不探测 Session、不绑定端口、不需要真实 Whistle）。生产装配是否真的接上了依赖由
// wiring_test.go 与 integration_test.go 证明；“状态文件真的被原子写入并删除”由使用真实
// observers.Writer 的用例证明。

// waitFixtureObservationID 是假观察使用的 UUID v4；observers 包要求文件名是 v4。
const waitFixtureObservationID = "33333333-3333-4333-8333-333333333333"

// fakeWaitEntry 是命令层的假观察入口。
type fakeWaitEntry struct {
	observation Observation
	err         error
	// calls 与 options 记录 Prepare 的调用事实：参数默认值与 count/timeout 解析都靠它断言。
	calls   int
	options wait.Options
}

// Prepare 实现 WaitEntry。
func (f *fakeWaitEntry) Prepare(_ context.Context, options wait.Options) (Observation, error) {
	f.calls++
	f.options = options
	if f.err != nil {
		return nil, f.err
	}
	return f.observation, nil
}

// fakeWaitObservation 是可编排的观察。
//
// events 按顺序交给 Run 的回调；blockUntilCancel 模拟真实入口在 ctx 取消时才收尾的行为；
// onRun 用来在“观察进行中”检查状态文件，避免用另一个 goroutine 读输出造成竞态。
type fakeWaitObservation struct {
	closed int
	ready  wait.Ready
	// id 覆盖 ObservationID()：用来构造“ready 与观察身份不一致”的装配错误。
	id      string
	events  []observe.Event
	runErr  error
	pause   time.Duration
	onRun   func()
	origin  source.Source
	hasSrc  bool
	counter wait.Counters
	snap    observe.Snapshot

	blockUntilCancel bool
	started          chan struct{}
}

// Close 实现 Observation，记录真实调用次数而不是吞掉重复关闭。
func (f *fakeWaitObservation) Close() { f.closed++ }

// Ready 实现 Observation。
func (f *fakeWaitObservation) Ready() wait.Ready { return f.ready }

// ObservationID 实现 Observation。
func (f *fakeWaitObservation) ObservationID() string {
	if f.id != "" {
		return f.id
	}
	return f.ready.ObservationID
}

// SessionID 实现 Observation。
func (f *fakeWaitObservation) SessionID() string { return f.ready.SessionID }

// Counters 实现 Observation。
func (f *fakeWaitObservation) Counters() wait.Counters { return f.counter }

// Snapshot 实现 Observation。
func (f *fakeWaitObservation) Snapshot() observe.Snapshot { return f.snap }

// Source 实现 Observation。
func (f *fakeWaitObservation) Source() (source.Source, bool) { return f.origin, f.hasSrc }

// Run 实现 Observation。
func (f *fakeWaitObservation) Run(ctx context.Context, emit func(observe.Event) error) error {
	if f.onRun != nil {
		f.onRun()
	}
	if f.blockUntilCancel {
		close(f.started)
		<-ctx.Done()
		return emit(observe.Event{Kind: observe.EventFailure, Failure: protocol.FromError(ctx.Err())})
	}
	for _, event := range f.events {
		if err := emit(event); err != nil {
			return err
		}
	}
	if f.pause > 0 {
		time.Sleep(f.pause)
	}
	return f.runErr
}

// fakeWaitObserver 记录观察者状态文件的调用并返回预置错误。
type fakeWaitObserver struct {
	mu        sync.Mutex
	updates   []observers.Counters
	phases    []observers.Phase
	closed    int
	updateErr error
	phaseErr  error
	closeErr  error
}

// Update 实现 Observer。
func (f *fakeWaitObserver) Update(counters observers.Counters) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, counters)
	return f.updateErr
}

// SetPhase 实现 Observer。
func (f *fakeWaitObserver) SetPhase(phase observers.Phase) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phases = append(f.phases, phase)
	return f.phaseErr
}

// Close 实现 Observer。
func (f *fakeWaitObserver) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return f.closeErr
}

// snapshot 返回调用记录副本。
func (f *fakeWaitObserver) snapshot() (updates []observers.Counters, phases []observers.Phase, closed int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]observers.Counters(nil), f.updates...),
		append([]observers.Phase(nil), f.phases...), f.closed
}

// fixtureWaitReady 构造一份身份自洽的 ready。
func fixtureWaitReady() wait.Ready {
	return wait.Ready{
		Mode:          wait.ModeTraffic,
		ObservationID: waitFixtureObservationID,
		SessionID:     fixtureSessionID,
		SourceEpoch:   fixtureIncarnation,
		ReadyAt:       "2026-11-04T00:00:00.000Z",
		BoundaryKind:  observe.BoundaryEndID,
	}
}

// fixtureWaitSource 构造带 observationId 的 source DTO。
func fixtureWaitSource() source.Source {
	origin := fixtureSource()
	origin.ObservationID = waitFixtureObservationID
	return origin
}

// waitTrafficEvent 构造一条终态交付事件。
func waitTrafficEvent(t *testing.T, id, startedAt, rawURL string, index int) observe.Event {
	t.Helper()
	return observe.Event{Kind: observe.EventItem, Item: &observe.Item{
		Capture: newCapture(id, startedAt, rawURL),
		Observation: observe.ItemObservation{
			SelectionIndex:    index,
			FirstMatchedAt:    startedAt,
			SelectedByFilter:  true,
			FinalFilterResult: filter.TruthTrue,
		},
	}}
}

// waitSummaryEvent 构造成功结束事件。
func waitSummaryEvent(reason observe.SummaryReason) observe.Event {
	matched := reason == observe.SummaryMatched
	matchedCount := 0
	if matched {
		matchedCount = 1
	}
	return observe.Event{Kind: observe.EventSummary, Summary: &observe.Summary{
		Matched:        matched,
		Reason:         reason,
		RequestedCount: 1,
		MatchedCount:   matchedCount,
		WaitedMs:       1110,
		Source:         fixtureWaitSource(),
		Completeness:   capture.FreezeCompleteness(true, nil),
		FilterDiagnostics: filter.Diagnostics{
			UnknownByField: map[filter.Field]int{},
		},
		Stats: observe.Stats{SelectedTargets: 1, DeliveredTargets: matchedCount},
	}}
}

// waitFailureEvent 构造失败结束事件。
func waitFailureEvent(code string, stats observe.Stats) observe.Event {
	return observe.Event{Kind: observe.EventFailure, Failure: protocol.NewError(
		protocol.CategoryOperational, code, "observation failed", nil)}
}

// waitSpecFor 用假依赖组装命令树。
func waitSpecFor(entry WaitEntry, registrar ObserverRegistrar, interval time.Duration) cli.Spec {
	return specFor(Deps{
		Wait:             func(context.Context) (WaitEntry, error) { return entry, nil },
		Observers:        registrar,
		ObserverInterval: interval,
	})
}

// waitSuccessSpec 构造“一次成功观察 + 记录调用的写入端”的命令树。
func waitSuccessSpec(observation *fakeWaitObservation) (cli.Spec, *fakeWaitObserver) {
	writer := &fakeWaitObserver{}
	registrar := func(context.Context, string, string, string) (Observer, error) { return writer, nil }
	return waitSpecFor(&fakeWaitEntry{observation: observation}, registrar, time.Hour), writer
}

// waitFrameTypes 返回 NDJSON 帧的 type 序列。
func waitFrameTypes(frames []map[string]any) string {
	types := make([]string, 0, len(frames))
	for _, frame := range frames {
		kind, _ := frame["type"].(string)
		types = append(types, kind)
	}
	return strings.Join(types, ",")
}

// waitEnd 返回 NDJSON 的 end 帧。
func waitEnd(t *testing.T, frames []map[string]any) map[string]any {
	t.Helper()
	if len(frames) == 0 || frames[len(frames)-1]["type"] != "end" {
		t.Fatalf("last frame is not end: %v", frames)
	}
	return frames[len(frames)-1]
}

// waitEndMeta 返回 end 帧的 meta。
func waitEndMeta(t *testing.T, frames []map[string]any) map[string]any {
	t.Helper()
	meta, ok := waitEnd(t, frames)["meta"].(map[string]any)
	if !ok {
		t.Fatalf("end meta = %v", frames[len(frames)-1]["meta"])
	}
	return meta
}

// waitItemData 返回第 index 条 item 帧的 data。
func waitItemData(t *testing.T, frames []map[string]any, index int) map[string]any {
	t.Helper()
	for _, frame := range frames {
		if frame["type"] != "item" {
			continue
		}
		if frame["index"] == float64(index) {
			data, ok := frame["data"].(map[string]any)
			if !ok {
				t.Fatalf("item %d data = %v", index, frame["data"])
			}
			return data
		}
	}
	t.Fatalf("no item frame with index %d: %v", index, frames)
	return nil
}

// waitWarnings 返回 end 帧里的 warning code（按输出顺序，允许重复）。
func waitWarnings(t *testing.T, frames []map[string]any) []string {
	t.Helper()
	raw, _ := waitEnd(t, frames)["warnings"].([]any)
	codes := make([]string, 0, len(raw))
	for _, entry := range raw {
		warning, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		code, _ := warning["code"].(string)
		codes = append(codes, code)
	}
	return codes
}

// TestWaitModuleRegistration 锁住注册面与预算。
func TestWaitModuleRegistration(t *testing.T) {
	spec := waitSpecFor(&fakeWaitEntry{}, func(context.Context, string, string, string) (Observer, error) {
		return &fakeWaitObserver{}, nil
	}, 0)
	var found bool
	for _, module := range spec.Modules {
		if strings.Join(module.Path, " ") != "traffic wait" {
			continue
		}
		found = true
		if module.Descriptor.ID != "traffic.wait" || module.Descriptor.DataVersion != 2 {
			t.Fatalf("descriptor = %+v", module.Descriptor)
		}
		if module.MaxItemBytes != projection.DefaultItemBytes {
			t.Fatalf("MaxItemBytes = %d", module.MaxItemBytes)
		}
		if module.Collection != nil {
			t.Fatalf("wait must be an observation stream, got collection %+v", module.Collection)
		}
	}
	if !found {
		t.Fatal("traffic wait is not registered")
	}
}

// TestWaitValidationPrecedesDependencies 覆盖 count/timeout/select/filter 的 usage 校验。
func TestWaitValidationPrecedesDependencies(t *testing.T) {
	resolved, registered := 0, 0
	spec := specFor(Deps{
		Wait: func(context.Context) (WaitEntry, error) {
			resolved++
			return &fakeWaitEntry{observation: &fakeWaitObservation{ready: fixtureWaitReady()}}, nil
		},
		Observers: func(context.Context, string, string, string) (Observer, error) {
			registered++
			return &fakeWaitObserver{}, nil
		},
	})
	// 每个用例都带上必填过滤式：Cobra 的位置参数校验在 handler 之前，缺过滤式只会得到
	// CLI_ARGUMENT_INVALID，测不到各自参数的校验。
	cases := []struct {
		name string
		args []string
		code string
	}{
		{"count-zero", []string{"example.test", "--count", "0"}, protocol.CodeArgumentInvalid},
		{"count-too-large", []string{"example.test", "--count", "501"}, protocol.CodeArgumentInvalid},
		{"count-leading-zero", []string{"example.test", "--count", "007"}, protocol.CodeArgumentInvalid},
		{"count-decimal", []string{"example.test", "--count", "1.5"}, protocol.CodeArgumentInvalid},
		{"count-empty", []string{"example.test", "--count="}, protocol.CodeArgumentInvalid},
		{"timeout-zero", []string{"example.test", "--timeout", "0s"}, protocol.CodeArgumentInvalid},
		{"timeout-too-long", []string{"example.test", "--timeout", "25h"}, protocol.CodeArgumentInvalid},
		{"timeout-decimal", []string{"example.test", "--timeout", "1.5s"}, protocol.CodeArgumentInvalid},
		{"timeout-unitless", []string{"example.test", "--timeout", "30"}, protocol.CodeArgumentInvalid},
		{"timeout-compound", []string{"example.test", "--timeout", "1h30m"}, protocol.CodeArgumentInvalid},
		{"timeout-uppercase", []string{"example.test", "--timeout", "30S"}, protocol.CodeArgumentInvalid},
		{"timeout-whitespace", []string{"example.test", "--timeout", " 30s"}, protocol.CodeArgumentInvalid},
		{"select-unknown", []string{"example.test", "--select", "bogus"}, projection.CodeProjectionFieldUnknown},
		{"filter-syntax", []string{"m:post && reqH:("}, "FILTER_SYNTAX_INVALID"},
		{"method-list", []string{"m:get,"}, "FILTER_SYNTAX_INVALID"},
		{"status-short", []string{"s:50"}, "FILTER_SYNTAX_INVALID"},
		{"filter-empty", []string{""}, "FILTER_SYNTAX_INVALID"},
		{"filter-field", []string{"host:example"}, "FILTER_FIELD_UNKNOWN"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			args := append([]string{"traffic", "wait"}, testCase.args...)
			r := run(t, context.Background(), spec, args...)
			if r.code != protocol.ExitUsage {
				t.Fatalf("%v: %+v", testCase.args, r)
			}
			if code := errorCode(t, r); code != testCase.code {
				t.Fatalf("%v code = %s, want %s", testCase.args, code, testCase.code)
			}
			if r.stdout != "" {
				t.Fatalf("usage error wrote stdout: %q", r.stdout)
			}
		})
	}
	if resolved != 0 || registered != 0 {
		t.Fatalf("usage errors resolved dependencies: wait=%d observers=%d", resolved, registered)
	}
}

// TestWaitRoundUnsupportedFirst 校验 `--round` 先于全部参数校验。
func TestWaitRoundUnsupportedFirst(t *testing.T) {
	entry := &fakeWaitEntry{observation: &fakeWaitObservation{ready: fixtureWaitReady()}}
	spec := waitSpecFor(entry, func(context.Context, string, string, string) (Observer, error) {
		return &fakeWaitObserver{}, nil
	}, 0)
	cases := [][]string{
		{"traffic", "wait", "reqH:(", "--round", "1234", "--count", "0", "--select", "bogus"},
		{"traffic", "wait", "alpha", "beta", "--round", "1234"},
	}
	for _, args := range cases {
		r := run(t, context.Background(), spec, args...)
		if r.code != protocol.ExitUsage || errorCode(t, r) != CodeRoundUnsupported {
			t.Fatalf("%v: %+v", args, r)
		}
		if envelope := decodeErrorEnvelope(t, r.stderr); envelope.Command.ID != "traffic.wait" {
			t.Fatalf("%v command = %+v", args, envelope.Command)
		}
	}
	if entry.calls != 0 {
		t.Fatalf("Prepare was called %d times despite --round", entry.calls)
	}
}

// TestWaitRejectsRemovedNewFlag 校验 `--new` 按未知参数报 usage（ADR 0019 R35）。
func TestWaitRejectsRemovedNewFlag(t *testing.T) {
	spec := waitSpecFor(&fakeWaitEntry{}, nil, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test", "--new")
	if r.code != protocol.ExitUsage {
		t.Fatalf("--new: %+v", r)
	}
	if code := errorCode(t, r); code != protocol.CodeUnknownOption {
		t.Fatalf("--new code = %s", code)
	}
	if r.stdout != "" {
		t.Fatalf("--new wrote stdout: %q", r.stdout)
	}
	if !strings.Contains(r.stderr, "--new") {
		t.Fatalf("--new error must name the option: %s", r.stderr)
	}
}

// TestWaitRejectsExplicitJSON 校验观察 stream 拒绝显式 JSON（含 W2X_FORMAT）。
func TestWaitRejectsExplicitJSON(t *testing.T) {
	spec := waitSpecFor(&fakeWaitEntry{}, nil, 0)
	cases := []struct {
		name string
		env  map[string]string
		args []string
	}{
		{name: "flag", args: []string{"traffic", "wait", "example.test", "--format", "json"}},
		{
			name: "env",
			env:  map[string]string{cli.EnvFormat: "json"},
			args: []string{"traffic", "wait", "example.test"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			r := runWaitCLI(t, context.Background(), spec, testCase.env, testCase.args...)
			if r.code != protocol.ExitUsage {
				t.Fatalf("%v: %+v", testCase.args, r)
			}
			if code := errorCode(t, r); code != protocol.CodeFormatUnsupported {
				t.Fatalf("code = %s", code)
			}
		})
	}
}

// runWaitCLI 用可注入的环境变量执行一次 CLI 调用。
func runWaitCLI(t *testing.T, ctx context.Context, spec cli.Spec, env map[string]string, args ...string) result {
	t.Helper()
	var stdout, stderr strings.Builder
	code := cli.Run(ctx, cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		LookupEnv: func(key string) (string, bool) {
			value, ok := env[key]
			return value, ok
		},
	}, args, spec)
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// TestWaitPrepareFailureIsPreStartError 校验准入失败按 start 前错误处理。
func TestWaitPrepareFailureIsPreStartError(t *testing.T) {
	entry := &fakeWaitEntry{err: protocol.NewError(protocol.CategoryOperational,
		session.CodeNotRunning, "Traffic observation requires a running Session", nil)}
	registered := 0
	spec := waitSpecFor(entry, func(context.Context, string, string, string) (Observer, error) {
		registered++
		return &fakeWaitObserver{}, nil
	}, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure {
		t.Fatalf("prepare failure: %+v", r)
	}
	if r.stdout != "" {
		t.Fatalf("prepare failure wrote stdout: %q", r.stdout)
	}
	if code := errorCode(t, r); code != session.CodeNotRunning {
		t.Fatalf("stderr code = %s", code)
	}
	if registered != 0 {
		t.Fatal("observer was registered even though the observation was not prepared")
	}
}

// TestWaitObserverRegistrationFailureIsPreStartError 校验状态文件注册失败同样在 start 之前报错。
func TestWaitObserverRegistrationFailureIsPreStartError(t *testing.T) {
	ready := fixtureWaitReady()
	entry := &fakeWaitEntry{observation: &fakeWaitObservation{ready: ready}}
	spec := waitSpecFor(entry, func(context.Context, string, string, string) (Observer, error) {
		return nil, protocol.NewError(protocol.CategoryOperational,
			session.CodeStateIOFailed, "observer directory could not be created", nil)
	}, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure || r.stdout != "" {
		t.Fatalf("register failure: %+v", r)
	}
	if code := errorCode(t, r); code != session.CodeStateIOFailed {
		t.Fatalf("stderr code = %s", code)
	}
}

// TestWaitRejectsInconsistentReady 校验 ready 与观察身份不一致时按 internal 在 start 前失败。
func TestWaitRejectsInconsistentReady(t *testing.T) {
	ready := fixtureWaitReady()
	entry := &fakeWaitEntry{observation: &fakeWaitObservation{
		ready: ready,
		id:    "44444444-4444-4444-8444-444444444444",
	}}
	registered := 0
	spec := waitSpecFor(entry, func(context.Context, string, string, string) (Observer, error) {
		registered++
		return &fakeWaitObserver{}, nil
	}, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure || r.stdout != "" {
		t.Fatalf("inconsistent ready: %+v", r)
	}
	if code := errorCode(t, r); code != protocol.CodeInternal {
		t.Fatalf("code = %s", code)
	}
	if registered != 0 {
		t.Fatal("a state file was registered for an inconsistent ready")
	}
}

// TestWaitPhaseTransitionFailureClosesObserver 校验准备末尾的 SetPhase 失败会关掉已注册的文件。
func TestWaitPhaseTransitionFailureClosesObserver(t *testing.T) {
	ready := fixtureWaitReady()
	writer := &fakeWaitObserver{phaseErr: &observers.FenceError{Reason: observers.FenceSessionNotRunning}}
	entry := &fakeWaitEntry{observation: &fakeWaitObservation{ready: ready}}
	spec := waitSpecFor(entry, func(context.Context, string, string, string) (Observer, error) {
		return writer, nil
	}, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure || r.stdout != "" {
		t.Fatalf("phase failure: %+v", r)
	}
	if code := errorCode(t, r); code != session.CodeNotRunning {
		t.Fatalf("stderr code = %s", code)
	}
	if _, _, closed := writer.snapshot(); closed != 1 {
		t.Fatalf("close calls = %d", closed)
	}
}

// TestWaitStreamsItemsSummaryAndWarnings 覆盖成功路径的帧序列、投影与 warning 聚合。
func TestWaitStreamsItemsSummaryAndWarnings(t *testing.T) {
	ready := fixtureWaitReady()
	event := waitTrafficEvent(t, "opaque-1", "2026-11-04T00:00:01.000Z", "https://example.test/login", 0)
	// 让交付项带上 headers 截断事实，warning 才会出现 TRAFFIC_HEADERS_TRUNCATED。
	event.Item.Capture.Completeness = capture.FreezeCompleteness(false,
		[]capture.Reason{capture.ReasonResponseHeadersTruncated})
	observation := &fakeWaitObservation{
		ready:  ready,
		origin: fixtureWaitSource(),
		hasSrc: true,
		counter: wait.Counters{
			Rounds: 3, Polls: 4, ReadBytes: 2048, Decode: 3 * time.Millisecond, Eval: 2 * time.Millisecond,
		},
		snap: observe.Snapshot{
			Stats:                 observe.Stats{SelectedTargets: 1, DeliveredTargets: 1},
			PendingCandidateCount: 0,
		},
		events: []observe.Event{
			// R28 的两条 warning 同 code 不同 host：必须都保留，不能按 code 去重。
			{Kind: observe.EventWarning, Warning: &protocol.Warning{
				Code: "TRAFFIC_HTTPS_NOT_DECRYPTED", Message: "first", Details: protocol.Object{"host": "a.test"},
			}},
			{Kind: observe.EventWarning, Warning: &protocol.Warning{
				Code: "TRAFFIC_HTTPS_NOT_DECRYPTED", Message: "second", Details: protocol.Object{"host": "b.test"},
			}},
			event,
			waitSummaryEvent(observe.SummaryMatched),
		},
	}
	spec, writer := waitSuccessSpec(observation)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitOK || r.stderr != "" {
		t.Fatalf("wait: %+v", r)
	}
	frames := ndjsonFrames(t, r.stdout)
	if got := waitFrameTypes(frames); got != "start,item,item,item,end" {
		t.Fatalf("frames = %s", got)
	}
	if start := frames[0]["command"].(map[string]any); start["id"] != "traffic.wait" ||
		start["dataVersion"] != float64(2) {
		t.Fatalf("start command = %v", start)
	}
	// ready：身份字段齐全，且不含过滤式或 identity nonce。
	readyData := waitItemData(t, frames, 0)
	if readyData["itemType"] != "ready" || readyData["mode"] != "traffic" ||
		readyData["observationId"] != waitFixtureObservationID ||
		readyData["sessionId"] != fixtureSessionID ||
		readyData["sourceEpoch"] != fixtureIncarnation ||
		readyData["boundaryKind"] != string(observe.BoundaryEndID) {
		t.Fatalf("ready data = %v", readyData)
	}
	// traffic item：search 的同形状投影 + 与 traffic 同级的 observation（COMMANDS §3.1）。
	trafficData := waitItemData(t, frames, 1)
	traffic, ok := trafficData["traffic"].(map[string]any)
	if !ok || trafficData["itemType"] != "traffic" {
		t.Fatalf("traffic data = %v", trafficData)
	}
	if traffic["trafficId"] != "opaque-1" || traffic["state"] != "complete" {
		t.Fatalf("traffic = %v", traffic)
	}
	if origin, ok := traffic["source"].(map[string]any); !ok || origin["observationId"] != waitFixtureObservationID {
		t.Fatalf("traffic source = %v", traffic["source"])
	}
	itemObservation, ok := trafficData["observation"].(map[string]any)
	if !ok || itemObservation["selectionIndex"] != float64(0) ||
		itemObservation["selectedByFilter"] != true ||
		itemObservation["finalFilterResult"] != string(filter.TruthTrue) {
		t.Fatalf("data.observation = %v", trafficData["observation"])
	}
	// observation 是外层字段，不是 traffic 的第七个键：它描述本次观察，不是记录本身的事实。
	if _, nested := traffic["observation"]; nested {
		t.Fatalf("observation must not be nested in traffic: %v", traffic)
	}
	if _, ok := traffic["selected"].(map[string]any)["summary"]; !ok {
		t.Fatalf("default projection must be summary: %v", traffic["selected"])
	}
	// summary：唯一且带全部观察事实。
	summaryData := waitItemData(t, frames, 2)
	if summaryData["itemType"] != "summary" {
		t.Fatalf("summary data = %v", summaryData)
	}
	summary := summaryData["summary"].(map[string]any)
	if summary["matched"] != true || summary["reason"] != string(observe.SummaryMatched) ||
		summary["requestedCount"] != float64(1) || summary["matchedCount"] != float64(1) {
		t.Fatalf("summary = %v", summary)
	}
	if summary["source"].(map[string]any)["observationId"] != waitFixtureObservationID {
		t.Fatalf("summary source = %v", summary["source"])
	}
	// end：成功、count 含 ready、warnings 在 end 帧。
	end := waitEnd(t, frames)
	if end["ok"] != true {
		t.Fatalf("end = %v", end)
	}
	meta := waitEndMeta(t, frames)
	if meta["count"] != float64(3) || meta["partial"] != false || meta["itemStreamComplete"] != true {
		t.Fatalf("meta = %v", meta)
	}
	warnings := waitWarnings(t, frames)
	if countOf(warnings, "TRAFFIC_HTTPS_NOT_DECRYPTED") != 2 {
		t.Fatalf("R28 warnings were deduplicated: %v", warnings)
	}
	if countOf(warnings, "TRAFFIC_HEADERS_TRUNCATED") != 1 {
		t.Fatalf("warnings = %v", warnings)
	}
	// 状态文件：observing → delivering，结束关闭，并上报过计数。
	updates, phases, closed := writer.snapshot()
	if len(phases) != 2 || phases[0] != observers.PhaseObserving || phases[1] != observers.PhaseDelivering {
		t.Fatalf("phases = %v", phases)
	}
	if len(updates) == 0 {
		t.Fatal("observer counters were never reported")
	}
	last := updates[len(updates)-1]
	if last.Polls != 4 || last.BytesRead != 2048 || last.Delivered != 1 || last.Targets != 0 {
		t.Fatalf("observer counters = %+v", last)
	}
	if closed != 1 {
		t.Fatalf("close calls = %d", closed)
	}
}

// TestWaitItemLimitIncludesObservation 校验单 item 上限按完整 data 计量，含外层 observation。
//
// observation 与 traffic 同级后仍然是写出去的 payload 的一部分。这里先量出“去掉 observation”
// 的字节数，再把上限卡在它之上一个字节：只有计量范围覆盖整个 data 时，这条 item 才会被拒绝。
func TestWaitItemLimitIncludesObservation(t *testing.T) {
	events := []observe.Event{
		waitTrafficEvent(t, "opaque-1", "2026-11-04T00:00:01.000Z", "https://example.test/login", 0),
		waitSummaryEvent(observe.SummaryMatched),
	}
	newSpec := func() cli.Spec {
		spec, _ := waitSuccessSpec(&fakeWaitObservation{
			ready:  fixtureWaitReady(),
			origin: fixtureWaitSource(),
			hasSrc: true,
			events: events,
		})
		return spec
	}
	r := run(t, context.Background(), newSpec(), "traffic", "wait", "example.test")
	if r.code != protocol.ExitOK {
		t.Fatalf("unlimited run: %+v", r)
	}
	itemData := waitItemData(t, ndjsonFrames(t, r.stdout), 1)
	if _, ok := itemData["observation"].(map[string]any); !ok {
		t.Fatalf("item data has no observation: %v", itemData)
	}
	withoutObservation := make(map[string]any, len(itemData)-1)
	for key, value := range itemData {
		if key != "observation" {
			withoutObservation[key] = value
		}
	}
	encoded, err := protocol.MarshalValue(withoutObservation)
	if err != nil {
		t.Fatalf("marshal traffic-only item: %v", err)
	}
	limited := newSpec()
	limited.Modules = append([]cli.Module(nil), limited.Modules...)
	for i := range limited.Modules {
		if strings.Join(limited.Modules[i].Path, ".") == "traffic.wait" {
			limited.Modules[i].MaxItemBytes = len(encoded) + 1
		}
	}
	r = run(t, context.Background(), limited, "traffic", "wait", "example.test")
	if r.code != protocol.ExitUsage {
		t.Fatalf("item limit must count observation: %+v", r)
	}
	frames := ndjsonFrames(t, r.stdout)
	end := waitEnd(t, frames)
	errObject, _ := end["error"].(map[string]any)
	if errObject["code"] != protocol.CodeItemLimitExceeded {
		t.Fatalf("failed end = %v", end)
	}
	if meta := waitEndMeta(t, frames); meta["partial"] != false || meta["failurePhase"] != "validation" {
		t.Fatalf("meta = %v", meta)
	}
}

// countOf 统计 code 出现次数。
func countOf(values []string, want string) int {
	count := 0
	for _, value := range values {
		if value == want {
			count++
		}
	}
	return count
}

// TestWaitTimeoutIsSuccessfulEnd 校验 timeout 是成功结束（exit 0）并带 pending 摘要。
func TestWaitTimeoutIsSuccessfulEnd(t *testing.T) {
	summary := waitSummaryEvent(observe.SummaryTimeout)
	summary.Summary.PendingTargetIDs = []string{"opaque-pending"}
	summary.Summary.PendingCandidateCount = 2
	spec, _ := waitSuccessSpec(&fakeWaitObservation{
		ready:  fixtureWaitReady(),
		origin: fixtureWaitSource(),
		hasSrc: true,
		events: []observe.Event{summary},
	})
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test", "--timeout", "1s")
	if r.code != protocol.ExitOK || r.stderr != "" {
		t.Fatalf("timeout: %+v", r)
	}
	frames := ndjsonFrames(t, r.stdout)
	if got := waitFrameTypes(frames); got != "start,item,item,end" {
		t.Fatalf("frames = %s", got)
	}
	data := waitItemData(t, frames, 1)["summary"].(map[string]any)
	if data["reason"] != string(observe.SummaryTimeout) || data["matched"] != false ||
		data["pendingCandidateCount"] != float64(2) {
		t.Fatalf("summary = %v", data)
	}
	if len(data["pendingTargetIds"].([]any)) != 1 {
		t.Fatalf("pendingTargetIds = %v", data["pendingTargetIds"])
	}
	if meta := waitEndMeta(t, frames); meta["partial"] != false || meta["itemStreamComplete"] != true {
		t.Fatalf("meta = %v", meta)
	}
}

// TestWaitFailureEndIsUnique 校验观察失败只输出唯一 failed end，meta 带快照与 source。
func TestWaitFailureEndIsUnique(t *testing.T) {
	observation := &fakeWaitObservation{
		ready:  fixtureWaitReady(),
		origin: fixtureWaitSource(),
		hasSrc: true,
		snap: observe.Snapshot{
			Stats:                 observe.Stats{SelectedTargets: 2, DeliveredTargets: 1},
			PendingCandidateCount: 1,
			CoverageReasons:       []string{observe.ReasonAnchorEvictedReanchored},
		},
		events: []observe.Event{
			waitTrafficEvent(t, "opaque-1", "2026-11-04T00:00:01.000Z", "https://example.test/a", 0),
			waitFailureEvent(observe.CodeTargetLost, observe.Stats{}),
		},
	}
	spec, writer := waitSuccessSpec(observation)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure {
		t.Fatalf("failure: %+v", r)
	}
	if r.stderr != "" {
		t.Fatalf("post-start failure must not repeat the terminal error on stderr: %q", r.stderr)
	}
	frames := ndjsonFrames(t, r.stdout)
	if got := waitFrameTypes(frames); got != "start,item,item,end" {
		t.Fatalf("frames = %s", got)
	}
	end := waitEnd(t, frames)
	if end["ok"] != false {
		t.Fatalf("end = %v", end)
	}
	if code := end["error"].(map[string]any)["code"]; code != observe.CodeTargetLost {
		t.Fatalf("failed end code = %v", code)
	}
	meta := waitEndMeta(t, frames)
	if meta["partial"] != true || meta["itemStreamComplete"] != false || meta["count"] != float64(2) {
		t.Fatalf("meta = %v", meta)
	}
	observationMeta, ok := meta["observation"].(map[string]any)
	if !ok {
		t.Fatalf("meta.observation = %v", meta["observation"])
	}
	stats := observationMeta["stats"].(map[string]any)
	if stats["selectedTargets"] != float64(2) || stats["deliveredTargets"] != float64(1) {
		t.Fatalf("stats = %v", stats)
	}
	if observationMeta["pendingCandidateCount"] != float64(1) {
		t.Fatalf("pendingCandidateCount = %v", observationMeta["pendingCandidateCount"])
	}
	sourceMeta := meta["source"].(map[string]any)
	codes := sourceMeta["coverage"].(map[string]any)["reasonCodes"].([]any)
	joined := make([]string, 0, len(codes))
	for _, code := range codes {
		joined = append(joined, code.(string))
	}
	if !containsString(joined, source.ReasonNoEvictionLedger) ||
		!waitContains(joined, observe.ReasonAnchorEvictedReanchored) {
		t.Fatalf("coverage reasonCodes = %v", joined)
	}
	if _, _, closed := writer.snapshot(); closed != 1 {
		t.Fatalf("close calls = %d", closed)
	}
}

// waitContains 判断切片里是否包含某个值。
func waitContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// TestWaitFailureWithoutItemsIsNotPartial 校验只交付 ready 的失败不算 partial。
func TestWaitFailureWithoutItemsIsNotPartial(t *testing.T) {
	spec, _ := waitSuccessSpec(&fakeWaitObservation{
		ready:  fixtureWaitReady(),
		events: []observe.Event{waitFailureEvent(session.CodeNotRunning, observe.Stats{})},
	})
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	frames := ndjsonFrames(t, r.stdout)
	if r.code != protocol.ExitFailure || waitFrameTypes(frames) != "start,item,end" {
		t.Fatalf("failure without items: %+v", r)
	}
	if meta := waitEndMeta(t, frames); meta["partial"] != false || meta["count"] != float64(1) {
		t.Fatalf("meta = %v", meta)
	}
	if _, ok := waitEndMeta(t, frames)["source"]; ok {
		t.Fatal("a source was fabricated for an observation that never read")
	}
}

// TestWaitSelectProjectionReplacesDefault 校验显式 --select 替换默认、保序并首次去重。
func TestWaitSelectProjectionReplacesDefault(t *testing.T) {
	spec, _ := waitSuccessSpec(&fakeWaitObservation{
		ready:  fixtureWaitReady(),
		origin: fixtureWaitSource(),
		hasSrc: true,
		events: []observe.Event{
			waitTrafficEvent(t, "opaque-1", "2026-11-04T00:00:01.000Z", "https://example.test/a", 0),
			waitSummaryEvent(observe.SummaryMatched),
		},
	})
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test",
		"--select", "url", "--select", "rules", "--select", "url")
	if r.code != protocol.ExitOK {
		t.Fatalf("select: %+v", r)
	}
	selected := waitItemData(t, ndjsonFrames(t, r.stdout), 1)["traffic"].(map[string]any)["selected"].(map[string]any)
	if _, ok := selected["summary"]; ok {
		t.Fatalf("explicit --select kept the default summary: %v", selected)
	}
	if _, ok := selected["url"]; !ok {
		t.Fatalf("url is missing: %v", selected)
	}
	if _, ok := selected["matchedRules"]; !ok {
		t.Fatalf("matchedRules is missing: %v", selected)
	}
	// 保序：url 在 matchedRules 之前。
	if strings.Index(r.stdout, `"url":{"url"`) > strings.Index(r.stdout, `"matchedRules"`) {
		t.Fatalf("projection order changed: %s", r.stdout)
	}
}

// TestWaitTextFormat 校验 text 格式的 ready 行、item 块、summary 段与尾部注解。
func TestWaitTextFormat(t *testing.T) {
	observation := &fakeWaitObservation{
		ready:  fixtureWaitReady(),
		origin: fixtureWaitSource(),
		hasSrc: true,
		events: []observe.Event{
			waitTrafficEvent(t, "opaque-1", "2026-11-04T00:00:01.000Z", "https://example.test/login", 0),
			waitSummaryEvent(observe.SummaryMatched),
			{Kind: observe.EventWarning, Warning: &protocol.Warning{
				Code: "TRAFFIC_HTTPS_NOT_DECRYPTED", Message: "check CA trust",
			}},
		},
	}
	spec, _ := waitSuccessSpec(observation)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test", "--format", "text")
	if r.code != protocol.ExitOK || r.stderr != "" {
		t.Fatalf("text: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if !strings.HasPrefix(lines[0], "Ready: watching new traffic") ||
		!strings.Contains(lines[0], waitFixtureObservationID) {
		t.Fatalf("first text line = %q", lines[0])
	}
	for _, want := range []string{
		"Traffic: opaque-1",
		"State: complete",
		"Observation: selectionIndex=0",
		"Completeness: complete",
		"Wait: matched",
		"Matched: 1/1",
		"Waited: 1110ms",
		"Source: whistle-cache",
		"Coverage: retained-cache",
		"Warning [TRAFFIC_HTTPS_NOT_DECRYPTED]: check CA trust",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Fatalf("text output is missing %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, `"itemType"`) {
		t.Fatalf("text output contains a JSON frame: %s", r.stdout)
	}
}

// TestWaitReportsCountersOnInterval 校验等待期间按周期上报计数。
func TestWaitReportsCountersOnInterval(t *testing.T) {
	observation := &fakeWaitObservation{
		ready:   fixtureWaitReady(),
		origin:  fixtureWaitSource(),
		hasSrc:  true,
		counter: wait.Counters{Polls: 7, ReadBytes: 512, Rounds: 2},
		pause:   30 * time.Millisecond,
		events:  []observe.Event{waitSummaryEvent(observe.SummaryMatched)},
	}
	writer := &fakeWaitObserver{}
	spec := waitSpecFor(&fakeWaitEntry{observation: observation},
		func(context.Context, string, string, string) (Observer, error) { return writer, nil }, 2*time.Millisecond)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitOK {
		t.Fatalf("wait: %+v", r)
	}
	updates, _, closed := writer.snapshot()
	if len(updates) < 2 {
		t.Fatalf("updates = %d, want at least the initial report and one tick", len(updates))
	}
	if updates[0].Polls != 7 || updates[0].BytesRead != 512 {
		t.Fatalf("first update = %+v", updates[0])
	}
	if closed != 1 {
		t.Fatalf("close calls = %d", closed)
	}
}

// TestWaitObserverWriteFailureDoesNotOverrideFailure 校验写文件失败不盖过观察本身的结论。
func TestWaitObserverWriteFailureDoesNotOverrideFailure(t *testing.T) {
	writer := &fakeWaitObserver{updateErr: &observers.FenceError{Reason: observers.FenceSessionNotRunning}}
	spec := waitSpecFor(&fakeWaitEntry{observation: &fakeWaitObservation{
		ready:  fixtureWaitReady(),
		hasSrc: true,
		events: []observe.Event{waitFailureEvent(observe.CodeTargetLost, observe.Stats{})},
	}}, func(context.Context, string, string, string) (Observer, error) { return writer, nil }, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure {
		t.Fatalf("wait: %+v", r)
	}
	frames := ndjsonFrames(t, r.stdout)
	if code := waitEnd(t, frames)["error"].(map[string]any)["code"]; code != observe.CodeTargetLost {
		t.Fatalf("failed end code = %v", code)
	}
}

// TestWaitObserverWriteFailureFailsOtherwiseSuccessfulObservation 校验观察本来成功时上报写入失败。
func TestWaitObserverWriteFailureFailsOtherwiseSuccessfulObservation(t *testing.T) {
	writer := &fakeWaitObserver{updateErr: &observers.FenceError{Reason: observers.FenceSessionNotRunning}}
	spec := waitSpecFor(&fakeWaitEntry{observation: &fakeWaitObservation{
		ready:  fixtureWaitReady(),
		origin: fixtureWaitSource(),
		hasSrc: true,
		snap:   observe.Snapshot{Stats: observe.Stats{SelectedTargets: 1, DeliveredTargets: 1}},
		events: []observe.Event{waitSummaryEvent(observe.SummaryMatched)},
	}}, func(context.Context, string, string, string) (Observer, error) { return writer, nil }, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure || r.stderr != "" {
		t.Fatalf("write failure: %+v", r)
	}
	frames := ndjsonFrames(t, r.stdout)
	end := waitEnd(t, frames)
	if end["ok"] != false {
		t.Fatalf("end = %v", end)
	}
	if code := end["error"].(map[string]any)["code"]; code != session.CodeNotRunning {
		t.Fatalf("failed end code = %v", code)
	}
	// summary 已经写出，所以框架按“交付过数据 item”记 partial=true；itemStreamComplete 仍是 false，
	// 这次观察不能被当成完整结果使用。
	if meta := waitEndMeta(t, frames); meta["partial"] != true || meta["itemStreamComplete"] != false {
		t.Fatalf("meta = %v", meta)
	}
}

// TestWaitCloseFailureDoesNotFailSuccess 校验删除状态文件失败不把成功的观察改写成失败。
func TestWaitCloseFailureDoesNotFailSuccess(t *testing.T) {
	writer := &fakeWaitObserver{closeErr: errors.New("remove failed")}
	spec := waitSpecFor(&fakeWaitEntry{observation: &fakeWaitObservation{
		ready:  fixtureWaitReady(),
		origin: fixtureWaitSource(),
		hasSrc: true,
		events: []observe.Event{waitSummaryEvent(observe.SummaryMatched)},
	}}, func(context.Context, string, string, string) (Observer, error) { return writer, nil }, 0)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitOK {
		t.Fatalf("close failure: %+v", r)
	}
}

// TestWaitCancelClosesObserverAndRemovesStateFile 校验取消立即返回、失败帧是 CLI_COMMAND_CANCELLED，
// 并且真实写入端的状态文件在运行中存在、取消后被删除。
func TestWaitCancelClosesObserverAndRemovesStateFile(t *testing.T) {
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	target, err := paths.ObserversFile(fixtureSessionID, waitFixtureObservationID)
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	observation := &fakeWaitObservation{
		ready:            fixtureWaitReady(),
		origin:           fixtureWaitSource(),
		hasSrc:           true,
		blockUntilCancel: true,
		started:          make(chan struct{}),
	}
	var sawFile bool
	observation.onRun = func() {
		if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() {
			sawFile = true
		}
	}
	registrar, counted := waitCountedRegistrar(t, paths)
	spec := waitSpecFor(&fakeWaitEntry{observation: observation}, registrar, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-observation.started
		cancel()
	}()
	r := run(t, ctx, spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure {
		t.Fatalf("cancel: %+v", r)
	}
	frames := ndjsonFrames(t, r.stdout)
	if code := waitEnd(t, frames)["error"].(map[string]any)["code"]; code != protocol.CodeCancelled {
		t.Fatalf("failed end code = %v", code)
	}
	if !sawFile {
		t.Fatal("the observer state file did not exist while the observation was running")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file still exists after cancellation: %v", err)
	}
	if counted.closed != 1 || observation.closed != 1 {
		t.Fatalf("close calls: observer=%d observation=%d", counted.closed, observation.closed)
	}
}

// TestWaitStartFailureRemovesStateFile 校验准备成功但 start 写失败时也删除真实状态文件。
func TestWaitStartFailureRemovesStateFile(t *testing.T) {
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target, err := paths.ObserversFile(fixtureSessionID, waitFixtureObservationID)
	if err != nil {
		t.Fatal(err)
	}
	registrar, counted := waitCountedRegistrar(t, paths)
	var registered Observer
	t.Cleanup(func() {
		if registered != nil && counted.closed == 0 {
			_ = registered.Close()
		}
	})
	observation := &fakeWaitObservation{
		ready: fixtureWaitReady(),
		onRun: func() { t.Fatal("start failed; observation must not run") },
	}
	spec := waitSpecFor(&fakeWaitEntry{observation: observation},
		func(ctx context.Context, sessionID, incarnation, observationID string) (Observer, error) {
			registered, err = registrar(ctx, sessionID, incarnation, observationID)
			if err != nil {
				return nil, err
			}
			if _, err := os.Stat(target); err != nil {
				t.Fatalf("state file missing before start: %v", err)
			}
			return registered, nil
		}, time.Hour)
	r := runFailingStdout(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure || r.stdout != "" || r.stderr != "" {
		t.Fatalf("start failure: %+v", r)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file still exists after start failure: %v", err)
	}
	if counted.closed != 1 || observation.closed != 1 {
		t.Fatalf("close calls: observer=%d observation=%d", counted.closed, observation.closed)
	}
}

// TestWaitSuccessRemovesStateFile 校验成功结束时状态文件被删除。
func TestWaitSuccessRemovesStateFile(t *testing.T) {
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	target, err := paths.ObserversFile(fixtureSessionID, waitFixtureObservationID)
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	var state observers.State
	observation := &fakeWaitObservation{
		ready:  fixtureWaitReady(),
		origin: fixtureWaitSource(),
		hasSrc: true,
		events: []observe.Event{
			waitTrafficEvent(t, "opaque-1", "2026-11-04T00:00:01.000Z", "https://example.test/a", 0),
			waitSummaryEvent(observe.SummaryMatched),
		},
	}
	observation.onRun = func() {
		data, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read observer state file: %v", err)
		}
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatalf("decode observer state: %v", err)
		}
	}
	registrar, counted := waitCountedRegistrar(t, paths)
	spec := waitSpecFor(&fakeWaitEntry{observation: observation}, registrar, time.Hour)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitOK {
		t.Fatalf("wait: %+v", r)
	}
	if state.Command != observers.CommandTrafficWait || state.Phase != observers.PhaseObserving ||
		state.SessionID != fixtureSessionID || state.ObservationID != waitFixtureObservationID ||
		state.Incarnation != fixtureIncarnation || state.Process.PID != 4242 {
		t.Fatalf("observer state = %+v", state)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file still exists after success: %v", err)
	}
	if counted.closed != 1 || observation.closed != 1 {
		t.Fatalf("close calls: observer=%d observation=%d", counted.closed, observation.closed)
	}
}

// waitRealRegistrar 用真实 observers.Writer 构造注册函数。
//
// 进程身份与 durable state 都注入固定值：真实 darwin/linux 身份依赖 `/bin/ps`，而这里要验证的是
// 命令层与写入端的接线（文件出现与删除），不是身份采集本身。
func waitRealRegistrar(t *testing.T, paths storage.Paths) ObserverRegistrar {
	t.Helper()
	state := &session.RunningState{CurrentRun: session.CurrentRun{IncarnationID: fixtureIncarnation}}
	return func(_ context.Context, sessionID, incarnation, observationID string) (Observer, error) {
		return observers.Register(observers.Options{
			Paths:         paths,
			State:         waitStateReader{state: state},
			Identity:      waitIdentity{},
			PID:           4242,
			SessionID:     sessionID,
			Incarnation:   incarnation,
			Command:       observers.CommandTrafficWait,
			ObservationID: observationID,
		})
	}
}

// waitStateReader 是固定的 durable state 端口。
type waitStateReader struct{ state session.State }

// ReadState 实现 observers.StateReader。
func (r waitStateReader) ReadState(string) (session.State, error) { return r.state, nil }

// waitIdentity 是固定的进程身份端口。
type waitIdentity struct{}

// waitFixtureStartID 是固定的 birth token。
const waitFixtureStartID = "linux-proc-v1:11111111-1111-1111-1111-111111111111:7"

// Observe 返回固定 live 身份。
func (waitIdentity) Observe(int) process.Observation {
	return process.Live(waitFixtureStartID, process.PrecisionTick)
}

// Compare 用与生产实现相同的 token 语义比较。
func (waitIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	if observation.Status != process.StatusLive {
		return process.Comparison{Status: process.ComparisonUnknown, Reason: observation.Reason}
	}
	if expected == observation.ProcessStartID {
		return process.Comparison{Status: process.ComparisonSame}
	}
	return process.Comparison{Status: process.ComparisonReused}
}

// recordingWaitDiagnostics 记录 WaitModule 通过 CLI 框架上报的诊断终态。
type recordingWaitDiagnostics struct {
	outcomes []cli.DiagnosticOutcome
}

func (r *recordingWaitDiagnostics) Begin(cli.DiagnosticRequest) func(cli.DiagnosticOutcome) {
	return func(outcome cli.DiagnosticOutcome) {
		r.outcomes = append(r.outcomes, outcome)
	}
}

// waitFailingWriter 允许前 allow 次写成功，之后返回错误，模拟 summary 之后 end 帧写失败。
type waitFailingWriter struct {
	allow int
	calls int
}

func (w *waitFailingWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > w.allow {
		return 0, errors.New("broken pipe")
	}
	return len(p), nil
}

// TestWaitReportsDiagnosticWaitReason 覆盖 WaitModule 通过封闭通道上报 matched/timeout 及输出失败不带 waitReason。
func TestWaitReportsDiagnosticWaitReason(t *testing.T) {
	runCase := func(reason observe.SummaryReason, stdoutLimit int) (int, cli.DiagnosticOutcome) {
		observation := &fakeWaitObservation{
			ready: wait.Ready{
				Mode:          wait.ModeTraffic,
				ObservationID: waitFixtureObservationID,
				SessionID:     fixtureSessionID,
				SourceEpoch:   fixtureIncarnation,
				ReadyAt:       "2026-11-04T00:00:00.000Z",
				BoundaryKind:  observe.BoundaryEndID,
			},
			events: []observe.Event{{
				Kind: observe.EventSummary,
				Summary: &observe.Summary{
					Matched:        reason == observe.SummaryMatched,
					Reason:         reason,
					RequestedCount: 1,
					MatchedCount:   0,
					WaitedMs:       100,
					Source: source.Source{
						Kind:        source.KindWhistleCache,
						SessionID:   fixtureSessionID,
						SourceEpoch: fixtureIncarnation,
						Coverage:    source.Coverage{Scope: source.ScopeRetainedCache, Continuity: source.ContinuityUnknown},
					},
				},
			}},
		}
		deps := Deps{
			Wait: func(context.Context) (WaitEntry, error) {
				return &fakeWaitEntry{observation: observation}, nil
			},
			Observers: func(context.Context, string, string, string) (Observer, error) {
				return &fakeWaitObserver{}, nil
			},
		}
		hook := &recordingWaitDiagnostics{}
		spec := cli.Spec{
			Modules:     []cli.Module{WaitModule(deps)},
			Groups:      []cli.Group{Group()},
			Diagnostics: hook,
		}
		var stdout, stderr strings.Builder
		env := cli.Env{
			Stdin:     strings.NewReader(""),
			Stdout:    &stdout,
			Stderr:    &stderr,
			LookupEnv: func(string) (string, bool) { return "", false },
		}
		if stdoutLimit > 0 {
			env.Stdout = &waitFailingWriter{allow: stdoutLimit}
		}
		code := cli.Run(context.Background(), env, []string{"traffic", "wait", "d:api.example.test"}, spec)
		if len(hook.outcomes) != 1 {
			t.Fatalf("diagnostic outcomes = %+v, want 1", hook.outcomes)
		}
		return code, hook.outcomes[0]
	}

	if code, outcome := runCase(observe.SummaryMatched, 0); code != protocol.ExitOK || !outcome.Success || outcome.WaitReason != cli.WaitReasonMatched {
		t.Fatalf("matched: code=%d outcome=%+v", code, outcome)
	}
	if code, outcome := runCase(observe.SummaryTimeout, 0); code != protocol.ExitOK || !outcome.Success || outcome.WaitReason != cli.WaitReasonTimeout {
		t.Fatalf("timeout: code=%d outcome=%+v", code, outcome)
	}
	// start(1) + ready(2) + summary(3) 成功，end(4) 失败 -> CLI_OUTPUT_FAILED 且不带 waitReason。
	if code, outcome := runCase(observe.SummaryTimeout, 3); code != protocol.ExitFailure || outcome.Success ||
		outcome.Category != protocol.CategoryOutput || outcome.Code != protocol.CodeOutputFailed || outcome.WaitReason != "" {
		t.Fatalf("output failed after summary: code=%d outcome=%+v", code, outcome)
	}
}
