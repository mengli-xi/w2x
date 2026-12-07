package diagnostics

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"w2x/internal/buildinfo"
	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// eventFor 构造一条合法事件；timestamp 用来区分不同行。
func eventFor(command string, durationMs int64, stamp string) Event {
	return Event{
		SchemaVersion: SchemaVersion,
		Timestamp:     stamp,
		W2xVersion:    "1.2.3",
		Flavor:        "distribution",
		Command:       Command{ID: command, DataVersion: 1},
		Outcome:       Outcome{Status: OutcomeSuccess},
		DurationMs:    durationMs,
		Lifecycle:     string(session.StatusRunning),
	}
}

// TestFileLogPermissionsAndLayout 覆盖目录 0700、文件 0600 与固定文件名。
func TestFileLogPermissionsAndLayout(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	if ok := NewFileLog(h.paths).Append(state.Identity().ID, eventFor("traffic.search", 5, "2026-11-20T10:00:00.000Z")); !ok {
		t.Fatal("append must succeed for an existing session")
	}
	directory, err := h.paths.SessionDiagnosticsDirectory(state.Identity().ID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	dirInfo, err := os.Stat(directory)
	if err != nil {
		t.Fatalf("stat diagnostics directory: %v", err)
	}
	if dirInfo.Mode().Perm() != storage.PrivateDirectoryMode {
		t.Fatalf("diagnostics directory mode = %v, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(h.eventsPath(t, state.Identity().ID))
	if err != nil {
		t.Fatalf("stat events file: %v", err)
	}
	if fileInfo.Mode().Perm() != storage.PrivateFileMode {
		t.Fatalf("events file mode = %v, want 0600", fileInfo.Mode().Perm())
	}
	if base := filepath.Base(h.eventsPath(t, state.Identity().ID)); base != EventsFileName {
		t.Fatalf("events file name = %q, want %q", base, EventsFileName)
	}
}

// TestFileLogRotatesAndKeepsOnePrevious 覆盖单文件上限轮转与“只保留上一份”。
func TestFileLogRotatesAndKeepsOnePrevious(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	path := h.eventsPath(t, state.Identity().ID)
	sink := NewFileLog(h.paths)
	// 用 600 字节上限模拟 3 MiB：v2 一行约 270 字节，因此第三行必然触发轮转。
	sink.fileBytes = 600
	previousPath := filepath.Join(filepath.Dir(path), PreviousEventsFileName)

	for index := 0; index < 5; index++ {
		if ok := sink.Append(state.Identity().ID, eventFor("traffic.search", int64(index), "2026-11-20T10:00:00.000Z")); !ok {
			t.Fatalf("append %d must succeed", index)
		}
	}
	currentInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat current: %v", err)
	}
	if currentInfo.Size() > int64(sink.fileBytes) {
		t.Fatalf("current file size = %d, want <= %d", currentInfo.Size(), sink.fileBytes)
	}
	previousInfo, err := os.Stat(previousPath)
	if err != nil {
		t.Fatalf("previous rotation must exist: %v", err)
	}
	if previousInfo.Size() > int64(sink.fileBytes) {
		t.Fatalf("previous file size = %d, want <= %d", previousInfo.Size(), sink.fileBytes)
	}
	// 每一行都必须是完整 JSON：轮转不得产生半行。
	for _, file := range []string{path, previousPath} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, line := range splitLines(data) {
			var event map[string]any
			if err := json.Unmarshal(line, &event); err != nil {
				t.Fatalf("%s has a partial line %q: %v", file, line, err)
			}
		}
	}
	// 只保留上一份：不得出现 events.2.ndjson 之类的第三代文件。
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("read diagnostics dir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != EventsFileName && entry.Name() != PreviousEventsFileName {
			t.Fatalf("unexpected diagnostics entry %q", entry.Name())
		}
	}
}

// TestFileLogDropsOversizedCurrent 覆盖当前文件已超上限时整份退休而不是无限续写。
func TestFileLogDropsOversizedCurrent(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	directory, err := h.paths.SessionDiagnosticsDirectory(state.Identity().ID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
		t.Fatalf("ensure diagnostics dir: %v", err)
	}
	path := h.eventsPath(t, state.Identity().ID)
	oversized := strings.Repeat("x", 400)
	if err := storage.CreatePrivateFileExclusive(path, []byte(oversized)); err != nil {
		t.Fatalf("write oversized file: %v", err)
	}
	sink := NewFileLog(h.paths)
	sink.fileBytes = 500
	if ok := sink.Append(state.Identity().ID, eventFor("traffic.search", 1, "2026-11-20T10:00:00.000Z")); !ok {
		t.Fatal("append must succeed after retiring the oversized file")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat current: %v", err)
	}
	if info.Size() > 500 {
		t.Fatalf("current file size = %d, want <= 500", info.Size())
	}
	if events := readEventFile(t, path); len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
}

// TestFileLogConcurrentAppendsAreNotInterleaved 覆盖并发追加不产生交错半行。
func TestFileLogConcurrentAppendsAreNotInterleaved(t *testing.T) {
	const writers = 8
	const perWriter = 25
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	sink := NewFileLog(h.paths)

	var wg sync.WaitGroup
	failures := make(chan struct{}, writers*perWriter)
	for writer := 0; writer < writers; writer++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := 0; index < perWriter; index++ {
				if ok := sink.Append(state.Identity().ID, eventFor("traffic.search", int64(index), "2026-11-20T10:00:00.000Z")); !ok {
					failures <- struct{}{}
				}
			}
		}()
	}
	wg.Wait()
	close(failures)
	if len(failures) != 0 {
		t.Fatalf("%d concurrent appends failed", len(failures))
	}
	events := readEventFile(t, h.eventsPath(t, state.Identity().ID))
	if len(events) != writers*perWriter {
		t.Fatalf("events = %d, want %d", len(events), writers*perWriter)
	}
}

// TestFileLogRejectsSymlinkedDiagnosticsDirectory 覆盖诊断目录被换成符号链接时 fail closed。
func TestFileLogRejectsSymlinkedDiagnosticsDirectory(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	elsewhere := filepath.Join(h.home, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatalf("mkdir elsewhere: %v", err)
	}
	directory, err := h.paths.SessionDiagnosticsDirectory(state.Identity().ID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	if err := os.Symlink(elsewhere, directory); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if ok := NewFileLog(h.paths).Append(state.Identity().ID, eventFor("traffic.search", 1, "2026-11-20T10:00:00.000Z")); ok {
		t.Fatal("symlinked diagnostics directory must not be written through")
	}
	entries, err := os.ReadDir(elsewhere)
	if err != nil {
		t.Fatalf("read elsewhere: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("symlink target must stay empty, got %v", entries)
	}
}

// TestFileLogRejectsSymlinkedEventsFile 覆盖当前文件被换成符号链接时不跟随写入。
func TestFileLogRejectsSymlinkedEventsFile(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	directory, err := h.paths.SessionDiagnosticsDirectory(state.Identity().ID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
		t.Fatalf("ensure diagnostics dir: %v", err)
	}
	victim := filepath.Join(h.home, "victim.ndjson")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Symlink(victim, h.eventsPath(t, state.Identity().ID)); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if ok := NewFileLog(h.paths).Append(state.Identity().ID, eventFor("traffic.search", 1, "2026-11-20T10:00:00.000Z")); ok {
		t.Fatal("symlinked events file must not be written through")
	}
	data, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(data) != "keep\n" {
		t.Fatalf("symlink target content = %q, want unchanged", data)
	}
}

// TestFileLogSwallowsMissingSession 覆盖 Session 目录不存在时静默失败（不创建目录）。
func TestFileLogSwallowsMissingSession(t *testing.T) {
	h := newHarness(t)
	const unknown = "11111111-1111-4111-8111-111111111111"
	if ok := NewFileLog(h.paths).Append(unknown, eventFor("traffic.search", 1, "2026-11-20T10:00:00.000Z")); ok {
		t.Fatal("missing session must not accept a diagnostic")
	}
	if hasFile(t, h.paths.Root(), EventsFileName) {
		t.Fatal("diagnostic must not create a session directory or log file")
	}
}

// TestFileLogRejectsInvalidEvent 覆盖 schema 不合法的值不会被写进日志文件。
func TestFileLogRejectsInvalidEvent(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	sink := NewFileLog(h.paths)
	invalid := eventFor("traffic.search", 1, "2026-11-20T10:00:00.000Z")
	invalid.Outcome = Outcome{Status: OutcomeSuccess, Code: "LEAKED"}
	if ok := sink.Append(state.Identity().ID, invalid); ok {
		t.Fatal("invalid event must be dropped")
	}
	if _, err := os.Stat(h.eventsPath(t, state.Identity().ID)); !os.IsNotExist(err) {
		t.Fatalf("no log file expected: %v", err)
	}
}

// TestEventEncodeRoundTrip 覆盖事件序列化的稳定形状。
func TestEventEncodeRoundTrip(t *testing.T) {
	epoch := "22222222-2222-4222-8222-222222222222"
	event := eventFor("session.status", 7, "2026-11-20T10:00:00.000Z")
	event.Flavor = "personal"
	event.Outcome = Outcome{Status: OutcomeError, Category: "operational", Code: "SESSION_NOT_FOUND"}
	event.SourceEpoch = &epoch
	line, err := event.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if string(line[len(line)-1:]) != "\n" {
		t.Fatalf("encoded event must end with a newline: %q", line)
	}
	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded["schemaVersion"] != float64(SchemaVersion) || decoded["flavor"] != "personal" ||
		decoded["sourceEpoch"] != epoch || decoded["durationMs"] != float64(7) {
		t.Fatalf("decoded = %v", decoded)
	}
	self, ok := decoded["self"].(map[string]any)
	if !ok || self["cpuMs"] != nil || self["maxRssBytes"] != nil {
		t.Fatalf("self = %v, want explicit nulls", decoded["self"])
	}
	if _, hasWaitReason := decoded["waitReason"]; hasWaitReason {
		t.Fatalf("waitReason must be omitted for non-wait event: %v", decoded)
	}
	outcome, _ := decoded["outcome"].(map[string]any)
	if outcome["status"] != "error" || outcome["category"] != "operational" || outcome["code"] != "SESSION_NOT_FOUND" {
		t.Fatalf("outcome = %v", outcome)
	}

	// traffic.wait 成功事件序列化必须包含 waitReason 且字段顺序稳定。
	cpu := int64(12)
	rss := int64(1048576)
	waitEvent := eventFor("traffic.wait", 8010, "2026-11-20T10:00:08.010Z")
	waitEvent.Command.DataVersion = 2
	waitEvent.Self = SelfMetrics{CPUMs: &cpu, MaxRSSBytes: &rss}
	waitEvent.WaitReason = WaitReasonTimeout
	waitLine, err := waitEvent.Encode()
	if err != nil {
		t.Fatalf("Encode wait event: %v", err)
	}
	var waitDecoded map[string]any
	if err := json.Unmarshal(waitLine, &waitDecoded); err != nil {
		t.Fatalf("decode wait event: %v", err)
	}
	if waitDecoded["waitReason"] != "timeout" {
		t.Fatalf("waitReason = %v, want timeout", waitDecoded["waitReason"])
	}
	waitSelf, _ := waitDecoded["self"].(map[string]any)
	if waitSelf["cpuMs"] != float64(12) || waitSelf["maxRssBytes"] != float64(1048576) {
		t.Fatalf("wait self = %v", waitSelf)
	}
}

// TestEventEncodeRejectsInvalidFields 覆盖编码前对封闭字段的校验。
func TestEventEncodeRejectsInvalidFields(t *testing.T) {
	valid := eventFor("session.status", 1, "2026-11-20T10:00:00.000Z")
	epoch := "not-a-uuid"
	neg := int64(-1)
	cases := map[string]func(*Event){
		"schema version v1": func(e *Event) { e.SchemaVersion = 1 },
		"schema version v3": func(e *Event) { e.SchemaVersion = 3 },
		"timestamp":         func(e *Event) { e.Timestamp = "2026-11-20T10:00:00Z" },
		"version":           func(e *Event) { e.W2xVersion = "v 1" },
		"flavor":            func(e *Event) { e.Flavor = "debug" },
		"command id":        func(e *Event) { e.Command.ID = "session" },
		"data version":      func(e *Event) { e.Command.DataVersion = 0 },
		"duration":          func(e *Event) { e.DurationMs = -1 },
		"lifecycle":         func(e *Event) { e.Lifecycle = "zombie" },
		"source epoch":      func(e *Event) { e.SourceEpoch = &epoch },
		"self negative cpu": func(e *Event) { e.Self.CPUMs = &neg },
		"self negative rss": func(e *Event) { e.Self.MaxRSSBytes = &neg },
		"outcome status":    func(e *Event) { e.Outcome = Outcome{Status: "partial"} },
		"outcome code":      func(e *Event) { e.Outcome = Outcome{Status: OutcomeError, Category: "operational", Code: "bad"} },
		"outcome category": func(e *Event) {
			e.Outcome = Outcome{Status: OutcomeError, Category: "fatal", Code: "CODE"}
		},
		"success with code": func(e *Event) { e.Outcome = Outcome{Status: OutcomeSuccess, Code: "CODE"} },
		"waitReason on non-wait": func(e *Event) {
			e.WaitReason = WaitReasonMatched
		},
		"waitReason missing on successful wait": func(e *Event) {
			e.Command.ID = "traffic.wait"
			e.WaitReason = ""
		},
		"waitReason invalid on successful wait": func(e *Event) {
			e.Command.ID = "traffic.wait"
			e.WaitReason = "cancelled"
		},
		"waitReason on failed wait": func(e *Event) {
			e.Command.ID = "traffic.wait"
			e.Outcome = Outcome{Status: OutcomeError, Category: "operational", Code: "CLI_COMMAND_CANCELLED"}
			e.WaitReason = WaitReasonTimeout
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			event := valid
			mutate(&event)
			if _, err := event.Encode(); err == nil {
				t.Fatalf("event %+v must be rejected", event)
			}
		})
	}
}

// TestDefaultRecorderProductionWiring 覆盖生产装配：真实构造函数、真实 HOME、真实落盘。
//
// 它不依赖 ps 或网络；断言的是“用 DefaultRecorder 构造出来的依赖不为 nil，并且走到每个关键依赖
// 第一次被调用的地方”：state 仓库读 state、workspace discovery 读绑定、文件 sink 写 events.ndjson。
func TestDefaultRecorderProductionWiring(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	recorder, err := DefaultRecorder()
	if err != nil {
		t.Fatalf("DefaultRecorder: %v", err)
	}
	if recorder.repository == nil || recorder.workspaces == nil || recorder.sink == nil {
		t.Fatalf("production recorder has nil dependencies: %+v", recorder)
	}
	if recorder.clock == nil || recorder.version == "" || recorder.flavor == "" {
		t.Fatalf("production recorder defaults are missing: %+v", recorder)
	}
	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.status", DataVersion: 2},
		Selector:   selectorOf(state.Identity().ID),
	})
	if finish == nil {
		t.Fatal("production recorder must resolve an existing session")
	}
	finish(cli.DiagnosticOutcome{Success: true})
	events := h.readEvents(t, state.Identity().ID)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	if events[0]["flavor"] != string(buildinfo.Flavor) {
		t.Fatalf("flavor = %v, want %q", events[0]["flavor"], buildinfo.Flavor)
	}
	if events[0]["w2xVersion"] == "" {
		t.Fatalf("version must be filled from buildinfo: %v", events[0])
	}
}

// TestDefaultRecorderResolvesNothingWithoutTarget 覆盖生产装配在没有目标时不写任何文件。
func TestDefaultRecorderResolvesNothingWithoutTarget(t *testing.T) {
	h := newHarness(t)
	h.seedSession(t, fixtureRunningState)
	recorder, err := DefaultRecorder()
	if err != nil {
		t.Fatalf("DefaultRecorder: %v", err)
	}
	// 临时 HOME 里没有任何 workspace 绑定，也没有 W2X_SESSION：解析必须安全地返回“不记”。
	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 1},
		LookupEnv:  func(string) (string, bool) { return "", false },
	})
	if finish != nil {
		t.Fatal("no target must not produce a ticket")
	}
	if hasFile(t, h.paths.Root(), EventsFileName) {
		t.Fatal("no diagnostic file expected")
	}
}

// failingSink 是永远写失败的 sink，用来验证“诊断写失败不影响命令”。
type failingSink struct {
	// calls 记录被调用次数。
	calls int
}

// Append 见 Sink。
func (s *failingSink) Append(string, Event) bool {
	s.calls++
	return false
}

// TestRecorderSwallowsSinkFailure 覆盖 sink 写失败时命令侧什么都不发生。
func TestRecorderSwallowsSinkFailure(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	sink := &failingSink{}
	recorder, err := NewRecorder(Deps{
		Repository: h.repo,
		Workspaces: &fakeAttachments{},
		Sink:       sink,
		Clock:      h.clock,
		Version:    "1.2.3",
		Flavor:     "personal",
	})
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.stop", DataVersion: 2},
		Selector:   selectorOf(state.Identity().ID),
	})
	if finish == nil {
		t.Fatal("existing session must produce a ticket")
	}
	// 结束回调不返回错误：写失败只是“这条诊断丢了”。
	finish(cli.DiagnosticOutcome{Category: protocol.CategoryOperational, Code: "SESSION_BUSY"})
	if sink.calls != 1 {
		t.Fatalf("sink calls = %d, want 1", sink.calls)
	}
	if hasFile(t, h.paths.Root(), EventsFileName) {
		t.Fatal("failing sink must not leave a log file")
	}
}

// TestFileLogRejectsNonRegularEventsFile 覆盖当前文件不是普通文件时静默失败。
//
// 目录权限注不进去：EnsurePrivateChildDirectory 每次都会把诊断目录收敛回 0700。因此这里用最直接的
// 非普通文件（同名的目录）验证“写不进去就丢弃这条诊断”，且不留下半行。
func TestFileLogRejectsNonRegularEventsFile(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	directory, err := h.paths.SessionDiagnosticsDirectory(state.Identity().ID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
		t.Fatalf("ensure diagnostics dir: %v", err)
	}
	if err := os.Mkdir(h.eventsPath(t, state.Identity().ID), 0o700); err != nil {
		t.Fatalf("mkdir events path: %v", err)
	}
	if ok := NewFileLog(h.paths).Append(state.Identity().ID, eventFor("traffic.search", 2, "2026-11-20T10:00:00.000Z")); ok {
		t.Fatal("append onto a non-regular events path must report failure")
	}
	info, err := os.Stat(h.eventsPath(t, state.Identity().ID))
	if err != nil {
		t.Fatalf("stat events path: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("events path must stay a directory, got %v", info.Mode())
	}
	entries, err := os.ReadDir(h.eventsPath(t, state.Identity().ID))
	if err != nil {
		t.Fatalf("read events path: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed append must not leave entries behind: %v", entries)
	}
}
