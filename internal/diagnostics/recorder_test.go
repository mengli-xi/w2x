package diagnostics

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// readEventFile 读取一个 NDJSON 文件并逐行解析；不存在返回空切片。
func readEventFile(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("read %s: %v", path, err)
	}
	var events []map[string]any
	for _, line := range splitLines(data) {
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatalf("event line is not JSON: %q: %v", line, err)
		}
		events = append(events, event)
	}
	return events
}

// splitLines 按换行切分并丢弃空行，使“文件末尾没有换行”这类缺陷也能被发现（最后由断言检查）。
func splitLines(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for index, b := range data {
		if b != '\n' {
			continue
		}
		if index > start {
			lines = append(lines, data[start:index])
		}
		start = index + 1
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

// newRecorder 用真实 state 仓库 + 假 attachment 端口 + 文件 sink 构造 Recorder。
func (h *harness) newRecorder(t *testing.T, attachments session.WorkspaceAttachments) *Recorder {
	t.Helper()
	if attachments == nil {
		attachments = &fakeAttachments{}
	}
	recorder, err := NewRecorder(Deps{
		Repository: h.repo,
		Workspaces: attachments,
		Sink:       NewFileLog(h.paths),
		Clock:      h.clock,
		Version:    "1.2.3",
		Flavor:     "distribution",
	})
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	return recorder
}

// selectorOf 把固定 selector 包成 cli.DiagnosticRequest.Selector 的形状。
func selectorOf(value string) func() (string, bool) {
	return func() (string, bool) { return value, true }
}

// TestRecorderWritesSuccessEvent 覆盖成功命令写一行，且字段齐全、顺序固定。
func TestRecorderWritesSuccessEvent(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	recorder := h.newRecorder(t, nil)
	h.clock.step = fixtureDuration

	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 1},
		Selector:   selectorOf(runningName),
	})
	if finish == nil {
		t.Fatal("name selector for an existing session must produce a diagnostic ticket")
	}
	finish(cli.DiagnosticOutcome{Success: true})

	events := h.readEvents(t, state.Identity().ID)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	event := events[0]
	// 字段集合必须封闭：多一个键就说明有人把业务数据写进了诊断。
	wantKeys := []string{
		"schemaVersion", "timestamp", "w2xVersion", "flavor", "command", "outcome",
		"durationMs", "lifecycle", "sourceEpoch", "self",
	}
	if len(event) != len(wantKeys) {
		t.Fatalf("event keys = %v, want exactly %v", keysOf(event), wantKeys)
	}
	for _, key := range wantKeys {
		if _, ok := event[key]; !ok {
			t.Fatalf("event is missing %q: %v", key, event)
		}
	}
	if _, hasWaitReason := event["waitReason"]; hasWaitReason {
		t.Fatalf("non-wait command must not carry waitReason: %v", event)
	}
	selfObj, ok := event["self"].(map[string]any)
	if !ok || len(selfObj) != 2 {
		t.Fatalf("self = %v, want object with cpuMs and maxRssBytes", event["self"])
	}
	if _, hasCPU := selfObj["cpuMs"]; !hasCPU {
		t.Fatalf("self missing cpuMs: %v", selfObj)
	}
	if _, hasRSS := selfObj["maxRssBytes"]; !hasRSS {
		t.Fatalf("self missing maxRssBytes: %v", selfObj)
	}
	if event["schemaVersion"] != float64(SchemaVersion) ||
		event["w2xVersion"] != "1.2.3" ||
		event["flavor"] != "distribution" ||
		event["timestamp"] != "2026-11-20T10:00:00.120Z" ||
		event["durationMs"] != float64(fixtureDuration.Milliseconds()) ||
		event["lifecycle"] != string(session.StatusRunning) {
		t.Fatalf("event = %v", event)
	}
	command, _ := event["command"].(map[string]any)
	if command["id"] != "traffic.search" || command["dataVersion"] != float64(1) {
		t.Fatalf("command = %v", command)
	}
	outcome, _ := event["outcome"].(map[string]any)
	if len(outcome) != 1 || outcome["status"] != "success" {
		t.Fatalf("outcome = %v", outcome)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("fixture must be running, got %T", state)
	}
	if event["sourceEpoch"] != running.CurrentRun.IncarnationID {
		t.Fatalf("sourceEpoch = %v, want %q", event["sourceEpoch"], running.CurrentRun.IncarnationID)
	}
}

// TestRecorderWritesErrorEvent 覆盖失败命令写 category/code，且不带 message/details。
func TestRecorderWritesErrorEvent(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	recorder := h.newRecorder(t, nil)

	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "traffic.detail", DataVersion: 1},
		Selector:   selectorOf(state.Identity().ID),
	})
	if finish == nil {
		t.Fatal("uuid selector for an existing session must produce a diagnostic ticket")
	}
	finish(cli.DiagnosticOutcome{
		Category: protocol.CategoryOperational,
		Code:     "TRAFFIC_NOT_FOUND",
	})

	events := h.readEvents(t, state.Identity().ID)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	outcome, _ := events[0]["outcome"].(map[string]any)
	if len(outcome) != 3 || outcome["status"] != "error" ||
		outcome["category"] != "operational" || outcome["code"] != "TRAFFIC_NOT_FOUND" {
		t.Fatalf("outcome = %v", outcome)
	}
}

// TestRecorderWritesNullSourceEpochWithoutRun 覆盖没有运行实例时 sourceEpoch 为 null。
func TestRecorderWritesNullSourceEpochWithoutRun(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureStoppedState)
	recorder := h.newRecorder(t, nil)

	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.status", DataVersion: 2},
		Selector:   selectorOf(stoppedName),
	})
	if finish == nil {
		t.Fatal("stopped session must still get a diagnostic ticket")
	}
	finish(cli.DiagnosticOutcome{Success: true})

	events := h.readEvents(t, state.Identity().ID)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	if events[0]["lifecycle"] != string(session.StatusStopped) {
		t.Fatalf("lifecycle = %v", events[0]["lifecycle"])
	}
	value, present := events[0]["sourceEpoch"]
	if !present || value != nil {
		t.Fatalf("sourceEpoch = %v (present=%v), want explicit null", value, present)
	}
}

// TestRecorderSkipsUnresolvableTargets 覆盖解析不到 Session 的命令不写任何文件。
func TestRecorderSkipsUnresolvableTargets(t *testing.T) {
	const unknown = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name   string
		req    cli.DiagnosticRequest
		attach *session.WorkspaceAttachment
	}{
		{
			name: "unknown positional",
			req: cli.DiagnosticRequest{
				Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 1},
				Selector:   selectorOf(unknown),
			},
		},
		{
			name: "invalid positional",
			req: cli.DiagnosticRequest{
				Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 1},
				Selector:   selectorOf("Not A Selector"),
			},
		},
		{
			name: "unknown environment",
			req: cli.DiagnosticRequest{
				Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 1},
				LookupEnv:  func(string) (string, bool) { return unknown, true },
			},
		},
		{
			name: "no target at all",
			req: cli.DiagnosticRequest{
				Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 1},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			state := h.seedSession(t, fixtureRunningState)
			finish := h.newRecorder(t, nil).Begin(tc.req)
			if finish != nil {
				t.Fatal("unresolvable target must not produce a diagnostic ticket")
			}
			if events := h.readEvents(t, state.Identity().ID); len(events) != 0 {
				t.Fatalf("events = %v, want none", events)
			}
		})
	}
}

// TestRecorderSkipsGlobalCommands 覆盖 `session new`/`session list` 不写诊断。
func TestRecorderSkipsGlobalCommands(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	recorder := h.newRecorder(t, nil)
	for _, id := range []string{"session.new", "session.list"} {
		finish := recorder.Begin(cli.DiagnosticRequest{
			Descriptor: protocol.Descriptor{ID: id, DataVersion: 2},
			Selector:   selectorOf(state.Identity().ID),
		})
		if finish != nil {
			t.Fatalf("%s must not be diagnosed", id)
		}
	}
	if events := h.readEvents(t, state.Identity().ID); len(events) != 0 {
		t.Fatalf("events = %v, want none", events)
	}
}

// TestRecorderSkipsKilledSession 覆盖命令结束时 Session 已不存在（例如 kill 成功）时不写诊断。
func TestRecorderSkipsKilledSession(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	recorder := h.newRecorder(t, nil)
	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.kill", DataVersion: 2},
		Selector:   selectorOf(state.Identity().ID),
	})
	if finish == nil {
		t.Fatal("kill must resolve its target before running")
	}
	directory, err := h.paths.SessionDirectory(state.Identity().ID)
	if err != nil {
		t.Fatalf("SessionDirectory: %v", err)
	}
	if err := os.RemoveAll(directory); err != nil {
		t.Fatalf("remove session: %v", err)
	}
	finish(cli.DiagnosticOutcome{Success: true})
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("diagnostics must not recreate a deleted session directory: %v", err)
	}
}

// TestRecorderWorkspaceOnlyIgnoresEnvironment 覆盖 `session detach` 语义：目标只按 workspace 绑定解析。
func TestRecorderWorkspaceOnlyIgnoresEnvironment(t *testing.T) {
	h := newHarness(t)
	attached := h.seedSession(t, fixtureRunningState)
	other := h.seedSession(t, fixtureStoppedState)
	attachment := addAttachment(t, h, attached)
	attachments := &fakeAttachments{attachment: &attachment}

	finish := h.newRecorder(t, attachments).Begin(cli.DiagnosticRequest{
		Descriptor:    protocol.Descriptor{ID: "session.detach", DataVersion: 2},
		WorkspaceOnly: true,
		// 环境变量指向另一个 Session：workspace-only 的命令必须忽略它。
		LookupEnv: func(string) (string, bool) { return other.Identity().ID, true },
	})
	if finish == nil {
		t.Fatal("workspace attachment must produce a diagnostic ticket")
	}
	finish(cli.DiagnosticOutcome{Success: true})

	if events := h.readEvents(t, attached.Identity().ID); len(events) != 1 {
		t.Fatalf("attached session events = %d, want 1", len(events))
	}
	if events := h.readEvents(t, other.Identity().ID); len(events) != 0 {
		t.Fatalf("environment session events = %v, want none", events)
	}
	if attachments.calls != 1 {
		t.Fatalf("workspace attachment calls = %d, want 1", attachments.calls)
	}
}

// TestRecorderResolvesEnvironmentBeforeWorkspace 覆盖 W2X_SESSION 优先于 workspace attachment。
func TestRecorderResolvesEnvironmentBeforeWorkspace(t *testing.T) {
	h := newHarness(t)
	attached := h.seedSession(t, fixtureRunningState)
	configured := h.seedSession(t, fixtureStoppedState)
	attachment := addAttachment(t, h, attached)
	attachments := &fakeAttachments{attachment: &attachment}

	finish := h.newRecorder(t, attachments).Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "traffic.wait", DataVersion: 1},
		LookupEnv:  func(string) (string, bool) { return configured.Identity().ID, true },
	})
	if finish == nil {
		t.Fatal("environment target must produce a diagnostic ticket")
	}
	finish(cli.DiagnosticOutcome{Success: true, WaitReason: cli.WaitReasonMatched})

	if events := h.readEvents(t, configured.Identity().ID); len(events) != 1 {
		t.Fatalf("environment session events = %d, want 1", len(events))
	}
	if events := h.readEvents(t, attached.Identity().ID); len(events) != 0 {
		t.Fatalf("attached session events = %v, want none", events)
	}
	if attachments.calls != 0 {
		t.Fatalf("workspace discovery must not be consulted when W2X_SESSION is set")
	}
}

// TestRecorderResolutionIsReadOnly 覆盖只读解析：开始诊断前后 go-v1 目录逐字节相同。
func TestRecorderResolutionIsReadOnly(t *testing.T) {
	h := newHarness(t)
	h.seedSession(t, fixtureRunningState)
	attachment := addAttachment(t, h, h.seedSession(t, fixtureStoppedState))
	root := h.paths.Root()
	before := snapshotTree(t, root)

	finish := h.newRecorder(t, &fakeAttachments{attachment: &attachment}).Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 1},
		LookupEnv:  func(string) (string, bool) { return stoppedName, true },
	})
	if finish == nil {
		t.Fatal("existing target must produce a diagnostic ticket")
	}
	after := snapshotTree(t, root)
	if diff := diffSnapshots(before, after); diff != "" {
		t.Fatalf("diagnostic resolution changed the state tree: %s", diff)
	}
}

// addAttachment 给夹具 Session 追加一条真实 attachment 记录，并返回与之匹配的只读投影。
func addAttachment(t *testing.T, h *harness, state session.State) session.WorkspaceAttachment {
	t.Helper()
	directory, err := h.paths.SessionDirectory(state.Identity().ID)
	if err != nil {
		t.Fatalf("SessionDirectory: %v", err)
	}
	workspacePath := filepath.Join(h.home, "workspace")
	if err := os.MkdirAll(workspacePath, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	hash := sha256Hex(workspacePath)
	attachment := session.Attachment{
		BindingID:     "33333333-3333-4333-8333-333333333333",
		WorkspacePath: workspacePath,
		WorkspaceHash: hash,
		AttachedAt:    "2026-11-20T10:00:00.000Z",
	}
	state.Identity().Attachments = []session.Attachment{attachment}
	encoded, err := session.EncodeState(state)
	if err != nil {
		t.Fatalf("EncodeState with attachment: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(filepath.Join(directory, "session.json"), encoded); err != nil {
		t.Fatalf("rewrite state: %v", err)
	}
	return session.WorkspaceAttachment{
		BindingID:     attachment.BindingID,
		SessionID:     state.Identity().ID,
		SessionName:   state.Identity().Name,
		WorkspacePath: attachment.WorkspacePath,
		WorkspaceHash: attachment.WorkspaceHash,
		AttachedAt:    attachment.AttachedAt,
	}
}

// TestRecorderWritesSelfMetricsAndNullWhenUnavailable 覆盖 self 字段正常值与不可得时显式写 null。
func TestRecorderWritesSelfMetricsAndNullWhenUnavailable(t *testing.T) {
	t.Run("measured values", func(t *testing.T) {
		h := newHarness(t)
		state := h.seedSession(t, fixtureRunningState)
		cpu := int64(18)
		rss := int64(33554432)
		recorder, err := NewRecorder(Deps{
			Repository:  h.repo,
			Workspaces:  &fakeAttachments{},
			Sink:        NewFileLog(h.paths),
			Clock:       h.clock,
			Version:     "1.2.3",
			Flavor:      "distribution",
			SelfMetrics: func() SelfMetrics { return SelfMetrics{CPUMs: &cpu, MaxRSSBytes: &rss} },
		})
		if err != nil {
			t.Fatalf("NewRecorder: %v", err)
		}
		finish := recorder.Begin(cli.DiagnosticRequest{
			Descriptor: protocol.Descriptor{ID: "values.update", DataVersion: 1},
			Selector:   selectorOf(state.Identity().ID),
		})
		finish(cli.DiagnosticOutcome{Success: true})
		events := h.readEvents(t, state.Identity().ID)
		if len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
		self, _ := events[0]["self"].(map[string]any)
		if self["cpuMs"] != float64(cpu) || self["maxRssBytes"] != float64(rss) {
			t.Fatalf("self = %v, want cpuMs=%d maxRssBytes=%d", self, cpu, rss)
		}
	})

	t.Run("unavailable writes explicit null", func(t *testing.T) {
		h := newHarness(t)
		state := h.seedSession(t, fixtureRunningState)
		recorder, err := NewRecorder(Deps{
			Repository:  h.repo,
			Workspaces:  &fakeAttachments{},
			Sink:        NewFileLog(h.paths),
			Clock:       h.clock,
			Version:     "1.2.3",
			Flavor:      "distribution",
			SelfMetrics: func() SelfMetrics { return SelfMetrics{} },
		})
		if err != nil {
			t.Fatalf("NewRecorder: %v", err)
		}
		finish := recorder.Begin(cli.DiagnosticRequest{
			Descriptor: protocol.Descriptor{ID: "values.update", DataVersion: 1},
			Selector:   selectorOf(state.Identity().ID),
		})
		finish(cli.DiagnosticOutcome{Success: true})
		events := h.readEvents(t, state.Identity().ID)
		if len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
		self, ok := events[0]["self"].(map[string]any)
		if !ok {
			t.Fatalf("self = %v", events[0]["self"])
		}
		if v, present := self["cpuMs"]; !present || v != nil {
			t.Fatalf("cpuMs = %v (present=%v), want explicit null", v, present)
		}
		if v, present := self["maxRssBytes"]; !present || v != nil {
			t.Fatalf("maxRssBytes = %v (present=%v), want explicit null", v, present)
		}
	})
}

// TestRecorderWaitReasonWhitelistAndFailureExclusion 覆盖 waitReason 白名单与失败路径不写入。
func TestRecorderWaitReasonWhitelistAndFailureExclusion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		commandID  string
		outcome    cli.DiagnosticOutcome
		wantEvents int
		wantReason string
	}{
		{
			name:       "wait matched",
			commandID:  "traffic.wait",
			outcome:    cli.DiagnosticOutcome{Success: true, WaitReason: cli.WaitReasonMatched},
			wantEvents: 1,
			wantReason: "matched",
		},
		{
			name:       "wait timeout",
			commandID:  "traffic.wait",
			outcome:    cli.DiagnosticOutcome{Success: true, WaitReason: cli.WaitReasonTimeout},
			wantEvents: 1,
			wantReason: "timeout",
		},
		{
			name:      "wait output failure drops waitReason",
			commandID: "traffic.wait",
			outcome: cli.DiagnosticOutcome{
				Success:    false,
				Category:   protocol.CategoryOutput,
				Code:       protocol.CodeOutputFailed,
				WaitReason: cli.WaitReasonMatched,
			},
			wantEvents: 1,
			wantReason: "",
		},
		{
			name:      "wait operational failure drops waitReason",
			commandID: "traffic.wait",
			outcome: cli.DiagnosticOutcome{
				Success:    false,
				Category:   protocol.CategoryOperational,
				Code:       "SESSION_NOT_RUNNING",
				WaitReason: cli.WaitReasonTimeout,
			},
			wantEvents: 1,
			wantReason: "",
		},
		{
			name:       "non-wait command ignores waitReason",
			commandID:  "traffic.search",
			outcome:    cli.DiagnosticOutcome{Success: true, WaitReason: cli.WaitReasonMatched},
			wantEvents: 1,
			wantReason: "",
		},
		{
			name:       "wait success without valid waitReason is rejected",
			commandID:  "traffic.wait",
			outcome:    cli.DiagnosticOutcome{Success: true, WaitReason: cli.WaitReason("arbitrary")},
			wantEvents: 0,
			wantReason: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			state := h.seedSession(t, fixtureRunningState)
			recorder := h.newRecorder(t, nil)
			finish := recorder.Begin(cli.DiagnosticRequest{
				Descriptor: protocol.Descriptor{ID: tc.commandID, DataVersion: 2},
				Selector:   selectorOf(state.Identity().ID),
			})
			finish(tc.outcome)
			events := h.readEvents(t, state.Identity().ID)
			if len(events) != tc.wantEvents {
				t.Fatalf("events = %d, want %d (%v)", len(events), tc.wantEvents, events)
			}
			if tc.wantEvents == 0 {
				return
			}
			raw, present := events[0]["waitReason"]
			if tc.wantReason == "" {
				if present {
					t.Fatalf("waitReason must be omitted, got %v", raw)
				}
				return
			}
			if !present || raw != tc.wantReason {
				t.Fatalf("waitReason = %v (present=%v), want %q", raw, present, tc.wantReason)
			}
		})
	}
}

// TestRecorderAfterAppendRunsAfterSinkAndSwallowsPanic 覆盖后置钩子时机、参数与 panic 隔离。
func TestRecorderAfterAppendRunsAfterSinkAndSwallowsPanic(t *testing.T) {
	h := newHarness(t)
	state := h.seedSession(t, fixtureRunningState)
	h.clock.step = fixtureDuration
	var gotInfo AfterAppendInfo
	var eventsAtHook int

	recorder, err := NewRecorder(Deps{
		Repository: h.repo,
		Workspaces: &fakeAttachments{},
		Sink:       NewFileLog(h.paths),
		Clock:      h.clock,
		Version:    "1.2.3",
		Flavor:     "personal",
		AfterAppend: func(info AfterAppendInfo) {
			gotInfo = info
			eventsAtHook = len(h.readEvents(t, state.Identity().ID))
			panic("after-append boom")
		},
	})
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	finish := recorder.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.status", DataVersion: 2},
		Selector:   selectorOf(state.Identity().ID),
	})
	finish(cli.DiagnosticOutcome{Success: true})

	if eventsAtHook != 1 {
		t.Fatalf("events written before AfterAppend = %d, want 1", eventsAtHook)
	}
	if gotInfo.State == nil || gotInfo.State.Lifecycle() != session.StatusRunning {
		t.Fatalf("AfterAppend state = %v, want running", gotInfo.State)
	}
	if gotInfo.FinishedAt.IsZero() {
		t.Fatal("AfterAppend FinishedAt must be set")
	}
}
