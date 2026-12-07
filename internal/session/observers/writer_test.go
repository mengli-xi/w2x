package observers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// 测试固定的身份事实。它们只用于构造 schema 合法的文档，不代表任何真实实例。
const (
	testSessionID     = "70000000-0000-4000-8000-000000000001"
	testObservationID = "70000000-0000-4000-8000-000000000002"
	testIncarnation   = "70000000-0000-4000-8000-000000000003"
	testStartID       = "linux-proc-v1:11111111-1111-1111-1111-111111111111:7"
	testOtherStartID  = "linux-proc-v1:11111111-1111-1111-1111-111111111111:8"
	testPID           = 4242
	testStartedAt     = "2026-11-06T10:00:00.000Z"
	testUpdatedAt     = "2026-11-06T10:00:05.000Z"
)

// fakeIdentity 是可控的进程身份端口。
//
// 它只用于单测的分类逻辑：真实身份另有平台测试覆盖（darwin 为 sysctl，Linux 为 /proc），这里不依赖系统进程表。
// 生产路径由 TestRegisterWithProductionWiring 覆盖。
type fakeIdentity struct {
	observation process.Observation
}

// Observe 返回固定 observation。
func (f fakeIdentity) Observe(int) process.Observation { return f.observation }

// Compare 用与生产实现相同的 token 语义比较。
func (f fakeIdentity) Compare(expected string, observation process.Observation) process.Comparison {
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

// fakeStates 是可控的 durable state 端口。
type fakeStates struct {
	state session.State
	err   error
}

// ReadState 返回固定 state。
func (f *fakeStates) ReadState(string) (session.State, error) { return f.state, f.err }

// runningState 构造一个只带 fence 所需字段的 running state。
//
// observer fence 只读 `CurrentRun.IncarnationID`，因此这里不需要完整的 run 证据；这也避免了在单测里
// 复制 lifecycle 夹具。
func runningState(incarnation string) session.State {
	return &session.RunningState{CurrentRun: session.CurrentRun{IncarnationID: incarnation}}
}

// validState 构造一份 schema 合法的状态文档。
func validState() State {
	return State{
		SchemaVersion: SchemaVersion,
		ObservationID: testObservationID,
		SessionID:     testSessionID,
		Incarnation:   testIncarnation,
		Command:       CommandTrafficWait,
		Phase:         PhaseObserving,
		Process:       ProcessIdentity{PID: testPID, ProcessStartID: testStartID},
		StartedAt:     testStartedAt,
		UpdatedAt:     testUpdatedAt,
		Counters:      Counters{Polls: 12, BytesRead: 2048, DecodeMs: 3, EvalMs: 2, Candidates: 1, Targets: 1, Delivered: 0},
		Self:          Self{},
	}
}

// testPaths 在临时 HOME 下构造状态布局。
func testPaths(t *testing.T) storage.Paths {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	return paths
}

// writeStateFile 直接写一份状态文件（用于 reader 的输入夹具）。
func writeStateFile(t *testing.T, paths storage.Paths, sessionID, observationID string, data []byte) string {
	t.Helper()
	directory, err := paths.ObserversDirectory(sessionID)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir observers: %v", err)
	}
	target, err := paths.ObserversFile(sessionID, observationID)
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		t.Fatalf("write state file: %v", err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatalf("chmod state file: %v", err)
	}
	return target
}

// mustEncode 编码一份状态文档，失败即终止用例。
func mustEncode(t *testing.T, state State) []byte {
	t.Helper()
	data, err := encodeState(state)
	if err != nil {
		t.Fatalf("encodeState: %v", err)
	}
	return data
}

// TestEncodeStateRejectsOversized 覆盖 4 KiB 上限。
func TestEncodeStateRejectsOversized(t *testing.T) {
	if MaxStateBytes != 4096 {
		t.Fatalf("MaxStateBytes = %d, want 4096", MaxStateBytes)
	}
	data := mustEncode(t, validState())
	if len(data) > MaxStateBytes {
		t.Fatalf("valid state is %d bytes, above the limit", len(data))
	}
	if _, err := encodeStateWithLimit(validState(), len(data)-1); !errors.Is(err, ErrStateTooLarge) {
		t.Fatalf("err = %v, want ErrStateTooLarge", err)
	}
}

// TestEncodeStateRejectsInvalidDocuments 覆盖写入前的形状校验。
func TestEncodeStateRejectsInvalidDocuments(t *testing.T) {
	cases := map[string]func(*State){
		"schema-version": func(state *State) { state.SchemaVersion = 2 },
		"observation-id": func(state *State) { state.ObservationID = "not-a-uuid" },
		"session-id":     func(state *State) { state.SessionID = "nope" },
		"incarnation":    func(state *State) { state.Incarnation = "nope" },
		"command":        func(state *State) { state.Command = "traffic.search" },
		"phase":          func(state *State) { state.Phase = "finished" },
		"pid":            func(state *State) { state.Process.PID = 0 },
		"start-id":       func(state *State) { state.Process.ProcessStartID = "bogus" },
		"timestamp":      func(state *State) { state.UpdatedAt = "2026-11-06T10:00:05Z" },
		"negative-count": func(state *State) { state.Counters.Polls = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			state := validState()
			mutate(&state)
			if _, err := encodeState(state); err == nil {
				t.Fatalf("invalid document must be rejected")
			}
		})
	}
}

// TestDecodeStateIsStrict 覆盖严格解码：未知版本、未知字段、重复 key 都拒绝。
func TestDecodeStateIsStrict(t *testing.T) {
	valid := mustEncode(t, validState())
	if _, err := decodeState(valid); err != nil {
		t.Fatalf("valid document: %v", err)
	}
	cases := map[string][]byte{
		"unknown-version": []byte(strings.Replace(string(valid), `"schemaVersion":1`, `"schemaVersion":2`, 1)),
		"unknown-field":   []byte(strings.Replace(string(valid), `"phase"`, `"extra":1,"phase"`, 1)),
		"duplicate-key":   []byte(strings.Replace(string(valid), `"phase"`, `"phase":"observing","phase"`, 1)),
	}
	for name, document := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeState(document); err == nil {
				t.Fatalf("strict decoding must reject the document")
			}
		})
	}
}

// TestRegisterWritesFirstDocument 覆盖注册与首份文档内容。
func TestRegisterWritesFirstDocument(t *testing.T) {
	paths := testPaths(t)
	now := func() time.Time { return time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC) }
	writer, err := Register(Options{
		Paths:         paths,
		State:         &fakeStates{state: runningState(testIncarnation)},
		Identity:      fakeIdentity{observation: process.Live(testStartID, process.PrecisionTick)},
		Now:           now,
		PID:           testPID,
		SessionID:     testSessionID,
		Incarnation:   testIncarnation,
		Command:       CommandTrafficWait,
		ObservationID: testObservationID,
		WriteInterval: time.Hour,
		SelfMetrics:   func() Self { return Self{} },
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	target, err := paths.ObserversFile(testSessionID, testObservationID)
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	state := readState(t, target)
	if state.SchemaVersion != SchemaVersion || state.ObservationID != testObservationID ||
		state.SessionID != testSessionID || state.Incarnation != testIncarnation {
		t.Fatalf("state identity = %+v", state)
	}
	if state.Command != CommandTrafficWait || state.Phase != PhasePreparing {
		t.Fatalf("command/phase = %s/%s", state.Command, state.Phase)
	}
	if state.Process.PID != testPID || state.Process.ProcessStartID != testStartID {
		t.Fatalf("process = %+v", state.Process)
	}
	if state.StartedAt != "2026-11-06T10:00:00.000Z" || state.UpdatedAt != state.StartedAt {
		t.Fatalf("timestamps = %s/%s", state.StartedAt, state.UpdatedAt)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file must be removed on Close, err = %v", err)
	}
}

// TestWriterPersistsCountersAndPhase 覆盖 Update/SetPhase 的落盘效果。
func TestWriterPersistsCountersAndPhase(t *testing.T) {
	paths := testPaths(t)
	writer := registerForTest(t, paths, &fakeStates{state: runningState(testIncarnation)})
	target := writer.target
	if err := writer.Update(Counters{Polls: 7, BytesRead: 4096, Candidates: 2, Targets: 1, Delivered: 1}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if state := readState(t, target); state.Counters.Polls != 0 {
		t.Fatalf("Update must not write immediately, polls = %d", state.Counters.Polls)
	}
	if err := writer.SetPhase(PhaseDelivering); err != nil {
		t.Fatalf("SetPhase: %v", err)
	}
	state := readState(t, target)
	if state.Phase != PhaseDelivering || state.Counters.Polls != 7 || state.Counters.BytesRead != 4096 ||
		state.Counters.Delivered != 1 {
		t.Fatalf("state after SetPhase = %+v", state)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestWriterWritesPeriodically 覆盖定期写入（不需要阶段变化）。
func TestWriterWritesPeriodically(t *testing.T) {
	paths := testPaths(t)
	writer := registerForTestWithInterval(t, paths, &fakeStates{state: runningState(testIncarnation)},
		10*time.Millisecond)
	if err := writer.Update(Counters{Polls: 3}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if state := readState(t, writer.target); state.Counters.Polls == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("periodic write did not publish the counters")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestWriterFenceRejectsWrites 覆盖“实例换代 / 非 running / state 消失”时拒写。
func TestWriterFenceRejectsWrites(t *testing.T) {
	cases := map[string]struct {
		states *fakeStates
		reason string
	}{
		"stopped":    {&fakeStates{state: &session.StoppedState{}}, FenceSessionNotRunning},
		"changed":    {&fakeStates{state: runningState("70000000-0000-4000-8000-0000000000ff")}, FenceIncarnationChanged},
		"missing":    {&fakeStates{}, FenceSessionMissing},
		"unreadable": {&fakeStates{err: errors.New("boom")}, FenceStateUnreadable},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			paths := testPaths(t)
			writer := registerForTest(t, paths, &fakeStates{state: runningState(testIncarnation)})
			before := readState(t, writer.target)
			writer.options.State = testCase.states
			err := writer.SetPhase(PhaseDelivering)
			var fenceErr *FenceError
			if !errors.As(err, &fenceErr) || fenceErr.Reason != testCase.reason {
				t.Fatalf("err = %v, want FenceError reason %s", err, testCase.reason)
			}
			after := readState(t, writer.target)
			if after.Phase != before.Phase || after.UpdatedAt != before.UpdatedAt {
				t.Fatalf("rejected write changed the file: %+v -> %+v", before, after)
			}
			// sticky 失败必须让调用方在下一次 Update 上看到。
			if updateErr := writer.Update(Counters{}); updateErr == nil {
				t.Fatalf("Update must surface the sticky failure")
			}
			if err := writer.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

// TestRegisterRejectsInvalidOptions 覆盖注册前置条件。
func TestRegisterRejectsInvalidOptions(t *testing.T) {
	paths := testPaths(t)
	base := func() Options {
		return Options{
			Paths:         paths,
			State:         &fakeStates{state: runningState(testIncarnation)},
			Identity:      fakeIdentity{observation: process.Live(testStartID, process.PrecisionTick)},
			PID:           testPID,
			SessionID:     testSessionID,
			Incarnation:   testIncarnation,
			Command:       CommandTrafficWait,
			ObservationID: testObservationID,
			SelfMetrics:   func() Self { return Self{} },
			WriteInterval: time.Hour,
		}
	}
	cases := map[string]func(*Options){
		"no-state-reader": func(options *Options) { options.State = nil },
		"bad-session-id":  func(options *Options) { options.SessionID = "nope" },
		"bad-incarnation": func(options *Options) { options.Incarnation = "nope" },
		"bad-command":     func(options *Options) { options.Command = "traffic.search" },
		"unknown-self": func(options *Options) {
			options.Identity = fakeIdentity{observation: process.Unknown(process.ReasonPermissionDenied)}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			options := base()
			mutate(&options)
			if _, err := Register(options); err == nil {
				t.Fatalf("invalid options must be rejected")
			}
		})
	}
	// 合法输入仍然可用（上面的用例不能因为共享临时目录而互相污染）。
	writer, err := Register(base())
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("second Close must be a no-op, got %v", err)
	}
}

// TestWriterLeavesNoTemporaryFiles 覆盖原子写不留半成品：目录里只有状态文件本身。
func TestWriterLeavesNoTemporaryFiles(t *testing.T) {
	paths := testPaths(t)
	writer := registerForTest(t, paths, &fakeStates{state: runningState(testIncarnation)})
	for index := 0; index < 5; index++ {
		if err := writer.SetPhase(PhaseObserving); err != nil {
			t.Fatalf("SetPhase: %v", err)
		}
	}
	directory := filepath.Dir(writer.target)
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != testObservationID+".json" {
		t.Fatalf("directory entries = %v", entries)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestWriterOwnIdentityIsRequired 覆盖“拿不到自身身份就不注册”。
func TestWriterOwnIdentityIsRequired(t *testing.T) {
	paths := testPaths(t)
	_, err := Register(Options{
		Paths:         paths,
		State:         &fakeStates{state: runningState(testIncarnation)},
		Identity:      fakeIdentity{observation: process.Unknown(process.ReasonIOFailed)},
		IdentityWait:  func(context.Context, time.Duration) bool { return true },
		PID:           testPID,
		SessionID:     testSessionID,
		Incarnation:   testIncarnation,
		Command:       CommandTrafficWait,
		ObservationID: testObservationID,
		SelfMetrics:   func() Self { return Self{} },
	})
	if err == nil {
		t.Fatalf("Register must fail without a birth token")
	}
}

// registerForTest 用默认间隔注册一个测试 writer。
func registerForTest(t *testing.T, paths storage.Paths, states StateReader) *Writer {
	t.Helper()
	return registerForTestWithInterval(t, paths, states, time.Hour)
}

// registerForTestWithInterval 用指定间隔注册一个测试 writer。
func registerForTestWithInterval(t *testing.T, paths storage.Paths, states StateReader, interval time.Duration) *Writer {
	t.Helper()
	writer, err := Register(Options{
		Paths:         paths,
		State:         states,
		Identity:      fakeIdentity{observation: process.Live(testStartID, process.PrecisionTick)},
		Now:           func() time.Time { return time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC) },
		PID:           testPID,
		SessionID:     testSessionID,
		Incarnation:   testIncarnation,
		Command:       CommandTrafficWait,
		ObservationID: testObservationID,
		WriteInterval: interval,
		SelfMetrics:   func() Self { return Self{} },
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return writer
}

// readState 读取并严格解码一个状态文件。
func readState(t *testing.T, path string) State {
	t.Helper()
	data, err := storage.ReadPrivateFileLimited(path, MaxStateBytes)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	state, err := decodeState(data)
	if err != nil {
		t.Fatalf("decode %s: %v", filepath.Base(path), err)
	}
	return state
}
