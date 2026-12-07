package record

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/config/definition"
	"w2x/internal/protocol"
)

// fakeRunner 记录输入并返回可编程输出。
type fakeRunner struct {
	createInput *definition.CreateRecordInput
	removeInput *definition.RemoveRecordInput
	statusInput *definition.RecordStatusInput
	lists       int

	startInput *definition.RecordStartInput
	lifecycle  []definition.RecordLifecycleInput
	roundsName *string
	rounds     int

	created   definition.RecordCreateData
	removed   definition.RecordRemoveData
	status    definition.RecordStatusData
	items     []definition.RecordListItem
	started   definition.RecordStartData
	converged definition.RecordRoundLifecycleData
	round     []definition.RecordRoundListItem
	warnings  []protocol.Warning
	hints     []protocol.Hint
	err       error
}

// CreateRecord 实现 Runner。
func (f *fakeRunner) CreateRecord(_ context.Context, input definition.CreateRecordInput,
) (definition.RecordCreateData, []protocol.Warning, error) {
	f.createInput = &input
	return f.created, f.warnings, f.err
}

// RemoveRecord 实现 Runner。
func (f *fakeRunner) RemoveRecord(_ context.Context, input definition.RemoveRecordInput,
) (definition.RecordRemoveData, []protocol.Warning, error) {
	f.removeInput = &input
	return f.removed, f.warnings, f.err
}

// ListRecords 实现 Runner。
func (f *fakeRunner) ListRecords(context.Context) ([]definition.RecordListItem, []protocol.Warning, error) {
	f.lists++
	return f.items, f.warnings, f.err
}

// StatusRecord 实现 Runner。
func (f *fakeRunner) StatusRecord(_ context.Context, input definition.RecordStatusInput,
) (definition.RecordStatusData, []protocol.Warning, error) {
	f.statusInput = &input
	return f.status, f.warnings, f.err
}

// ListRounds 实现 Runner。
func (f *fakeRunner) ListRounds(_ context.Context, input definition.RecordRoundsInput,
) ([]definition.RecordRoundListItem, []protocol.Warning, error) {
	f.rounds++
	value := input.Name
	f.roundsName = &value
	return f.round, f.warnings, f.err
}

// StartRound 实现 Runner。
func (f *fakeRunner) StartRound(_ context.Context, input definition.RecordStartInput,
) (definition.RecordStartData, []protocol.Warning, error) {
	f.startInput = &input
	return f.started, f.warnings, f.err
}

// StopRound 实现 Runner。
func (f *fakeRunner) StopRound(_ context.Context, input definition.RecordLifecycleInput,
) (definition.RecordRoundLifecycleData, []protocol.Warning, error) {
	f.lifecycle = append(f.lifecycle, input)
	return f.converged, f.warnings, f.err
}

// AbortRound 实现 Runner。
func (f *fakeRunner) AbortRound(_ context.Context, input definition.RecordLifecycleInput,
) (definition.RecordRoundLifecycleData, []protocol.Warning, []protocol.Hint, error) {
	f.lifecycle = append(f.lifecycle, input)
	return f.converged, f.warnings, f.hints, f.err
}

// runnerDeps 返回注入固定 runner 的命令依赖。
func runnerDeps(runner Runner) Deps {
	return Deps{Resolve: func(context.Context) (Runner, error) { return runner, nil }}
}

// runRecord 执行一次 CLI 调用。
func runRecord(t *testing.T, deps Deps, args ...string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, args, cli.Spec{Modules: Modules(deps), Groups: []cli.Group{Group()}})
	return code, out.String(), errBuf.String()
}

// decodeJSON 解析 envelope。
func decodeJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("not JSON: %q: %v", raw, err)
	}
	return value
}

// errorCode 取出 error.code。
func errorCode(t *testing.T, raw string) string {
	t.Helper()
	envelope := decodeJSON(t, raw)
	errorObject, _ := envelope["error"].(map[string]any)
	code, _ := errorObject["code"].(string)
	return code
}

// summary 构造一个 Record 投影。
func summary(name string) definition.RecordSummary {
	return definition.RecordSummary{SessionID: "22222222-2222-4222-8222-222222222222", Name: name,
		CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:00.000Z"}
}

// TestModuleContracts 覆盖八个 leaf、别名、dataVersion 与 list 聚合策略。
func TestModuleContracts(t *testing.T) {
	ids := map[string]bool{}
	aliases := map[string][]string{}
	for _, module := range Modules(Deps{}) {
		ids[module.Descriptor.ID] = true
		aliases[module.Descriptor.ID] = module.Aliases
		wantVersion := 1
		switch module.Descriptor.ID {
		case "record.status", "record.rounds", "record.start", "record.stop", "record.abort":
			// Round 改为规则激活账本（ADR 0017 R22），这些 leaf 的 dataVersion 是 2。
			wantVersion = 2
		}
		if module.Descriptor.DataVersion != wantVersion {
			t.Fatalf("%s dataVersion = %d, want %d", module.Descriptor.ID,
				module.Descriptor.DataVersion, wantVersion)
		}
	}
	for _, expected := range []string{
		"record.create", "record.remove", "record.list", "record.status",
		"record.rounds", "record.start", "record.stop", "record.abort",
	} {
		if !ids[expected] {
			t.Fatalf("missing module %s", expected)
		}
	}
	if len(aliases["record.create"]) != 1 || aliases["record.create"][0] != "new" {
		t.Fatalf("record create aliases = %v", aliases["record.create"])
	}
	list := ListModule(Deps{})
	if list.Collection == nil || list.Collection.MaxItems != 256 || list.Collection.EmptyText != "No records." {
		t.Fatalf("collection = %+v", list.Collection)
	}
}

// TestAliasExecutesCreate 覆盖 `record new` 别名。
func TestAliasExecutesCreate(t *testing.T) {
	runner := &fakeRunner{created: definition.RecordCreateData{Changed: true, Record: summary("login")}}
	code, stdout, stderr := runRecord(t, runnerDeps(runner), "record", "new", "login")
	if code != 0 || stderr != "" {
		t.Fatalf("alias: %d %s", code, stderr)
	}
	envelope := decodeJSON(t, stdout)
	if envelope["command"].(map[string]any)["id"] != "record.create" {
		t.Fatalf("command = %v", envelope["command"])
	}
	if runner.createInput == nil || runner.createInput.Name != "login" {
		t.Fatalf("create input = %+v", runner.createInput)
	}
	helpCode, helpStdout, helpStderr := runRecord(t, Deps{Resolve: func(context.Context) (Runner, error) {
		t.Fatal("help must not resolve the runner")
		return nil, nil
	}}, "record", "create", "--help")
	if helpCode != 0 || helpStderr != "" || !strings.Contains(helpStdout, "new") {
		t.Fatalf("help: code=%d stdout=%q stderr=%q", helpCode, helpStdout, helpStderr)
	}
}

// TestFlagsMapToUseCaseInputs 覆盖 create/remove/status 的参数投影。
func TestFlagsMapToUseCaseInputs(t *testing.T) {
	runner := &fakeRunner{
		created: definition.RecordCreateData{Changed: true, Record: summary("login")},
		removed: definition.RecordRemoveData{Changed: true, Record: summary("login"), DeletedRounds: 2},
		status:  definition.RecordStatusData{Record: summary("login")},
		items:   []definition.RecordListItem{{ItemType: "record", Record: summary("login")}},
	}
	deps := runnerDeps(runner)
	if code, _, stderr := runRecord(t, deps, "record", "create", "login"); code != 0 {
		t.Fatalf("create: %d %s", code, stderr)
	}
	if runner.createInput == nil || runner.createInput.Name != "login" {
		t.Fatalf("create input = %+v", runner.createInput)
	}
	if code, _, stderr := runRecord(t, deps, "record", "remove", "login", "--force"); code != 0 {
		t.Fatalf("remove: %d %s", code, stderr)
	}
	if runner.removeInput == nil || runner.removeInput.Name != "login" || !runner.removeInput.Force {
		t.Fatalf("remove input = %+v", runner.removeInput)
	}
	if code, _, stderr := runRecord(t, deps, "record", "status", "login"); code != 0 {
		t.Fatalf("status: %d %s", code, stderr)
	}
	if runner.statusInput == nil || runner.statusInput.Name != "login" {
		t.Fatalf("status input = %+v", runner.statusInput)
	}
	if code, _, stderr := runRecord(t, deps, "record", "list"); code != 0 || runner.lists != 1 {
		t.Fatalf("list: %d %s calls=%d", code, stderr, runner.lists)
	}
}

// TestTextOutputs 覆盖定义类命令的 text 输出与空列表。
func TestTextOutputs(t *testing.T) {
	runner := &fakeRunner{
		created: definition.RecordCreateData{Changed: true, Record: summary("login")},
		removed: definition.RecordRemoveData{Changed: true, Record: summary("login"), DeletedRounds: 2},
		status:  definition.RecordStatusData{Record: summary("login")},
		items:   []definition.RecordListItem{{ItemType: "record", Record: summary("login")}},
	}
	deps := runnerDeps(runner)
	code, stdout, stderr := runRecord(t, deps, "--format", "text", "record", "create", "login")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Record created: login") {
		t.Fatalf("create text: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runRecord(t, deps, "--format", "text", "record", "remove", "login", "--force")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Deleted rounds: 2") {
		t.Fatalf("remove text: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runRecord(t, deps, "--format", "text", "record", "status", "login")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Lifecycle: idle") {
		t.Fatalf("status text: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runRecord(t, deps, "--format", "text", "record", "list")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Record: login") {
		t.Fatalf("list text: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runRecord(t, runnerDeps(&fakeRunner{}), "--format", "text", "record", "list")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "No records.") {
		t.Fatalf("empty list: %d %q %q", code, stdout, stderr)
	}
}

// TestJSONShapeExposesNullRounds 覆盖 status 的空 Round 形状与 list item 结构。
func TestJSONShapeExposesNullRounds(t *testing.T) {
	runner := &fakeRunner{
		status: definition.RecordStatusData{Record: summary("login")},
		items:  []definition.RecordListItem{{ItemType: "record", Record: summary("login")}},
	}
	deps := runnerDeps(runner)
	code, stdout, stderr := runRecord(t, deps, "record", "status", "login")
	if code != 0 || stderr != "" {
		t.Fatalf("status: %d %s", code, stderr)
	}
	data := decodeJSON(t, stdout)["data"].(map[string]any)
	if data["activeRound"] != nil || data["lastRound"] != nil {
		t.Fatalf("data = %v", data)
	}
	record := data["record"].(map[string]any)
	for _, key := range []string{"sessionId", "name", "createdAt", "updatedAt", "revision",
		"currentRulesRevision", "roundCount", "activeRoundId", "lastRoundId"} {
		if _, present := record[key]; !present {
			t.Fatalf("record is missing %q: %v", key, record)
		}
	}
	if record["activeRoundId"] != nil || record["lastRoundId"] != nil {
		t.Fatalf("record = %v", record)
	}
	code, stdout, stderr = runRecord(t, deps, "record", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("list: %d %s", code, stderr)
	}
	item := decodeJSON(t, stdout)["data"].([]any)[0].(map[string]any)
	if item["itemType"] != "record" {
		t.Fatalf("item = %v", item)
	}
}

// TestErrorsSurfaceStableCodes 覆盖业务错误的 code 透传与 usage 错误。
func TestErrorsSurfaceStableCodes(t *testing.T) {
	runner := &fakeRunner{err: protocol.NewError(protocol.CategoryOperational, "RECORD_HAS_ROUNDS",
		"history", protocol.Object{"recordName": "login"})}
	code, _, stderr := runRecord(t, runnerDeps(runner), "record", "remove", "login")
	if code != 1 || errorCode(t, stderr) != "RECORD_HAS_ROUNDS" {
		t.Fatalf("remove: %d %s", code, stderr)
	}
	if code, _, stderr := runRecord(t, runnerDeps(&fakeRunner{}), "record", "create"); code != 2 ||
		errorCode(t, stderr) != protocol.CodeArgumentInvalid {
		t.Fatalf("missing name: %d %s", code, stderr)
	}
	if code, _, stderr := runRecord(t, runnerDeps(&fakeRunner{}), "record", "status", "a", "b"); code != 2 ||
		errorCode(t, stderr) != protocol.CodeArgumentInvalid {
		t.Fatalf("extra args: %d %s", code, stderr)
	}
}

// roundSummary 构造一个 Round 投影。
func roundSummary(id, status string) definition.RoundSummary {
	return definition.RoundSummary{
		ID: id, SessionID: "22222222-2222-4222-8222-222222222222", RecordName: "login",
		Sequence: 1, Status: status,
	}
}

// TestRoundLifecycleCommands 覆盖 start/stop/abort 的参数、输出与 hint。
func TestRoundLifecycleCommands(t *testing.T) {
	runner := &fakeRunner{
		started: definition.RecordStartData{
			Ready: true, Record: summary("login"), Round: roundSummary("round-1", "active"),
		},
		converged: definition.RecordRoundLifecycleData{
			Record: summary("login"), Round: roundSummary("round-1", "stopped"),
		},
	}
	code, out, _ := runRecord(t, runnerDeps(runner), "record", "start", "login")
	if code != 0 || runner.startInput == nil || runner.startInput.Name != "login" {
		t.Fatalf("start code=%d input=%+v stderr=%s", code, runner.startInput, out)
	}
	envelope := decodeJSON(t, out)
	data, _ := envelope["data"].(map[string]any)
	if data["ready"] != true || data["round"].(map[string]any)["status"] != "active" {
		t.Fatalf("data = %v", data)
	}
	// 缺少 name 是 usage 错误，且不解析用例依赖。
	if code, _, errOut := runRecord(t, runnerDeps(runner), "record", "start"); code != 2 {
		t.Fatalf("missing arg code = %d (%s)", code, errOut)
	}
	code, out, _ = runRecord(t, runnerDeps(runner), "record", "stop", "login")
	if code != 0 || len(runner.lifecycle) != 1 || runner.lifecycle[0].Name != "login" {
		t.Fatalf("stop code=%d lifecycle=%+v (%s)", code, runner.lifecycle, out)
	}
	runner.hints = []protocol.Hint{{
		Code: "SESSION_STOP_AFTER_ABORT", Kind: protocol.HintNextStep, Message: "stop it",
		Command: protocol.HintCommandOrNil([]string{"session", "stop"}, "22222222-2222-4222-8222-222222222222"),
	}}
	code, out, _ = runRecord(t, runnerDeps(runner), "record", "abort", "login")
	if code != 0 || len(runner.lifecycle) != 2 {
		t.Fatalf("abort code=%d lifecycle=%+v", code, runner.lifecycle)
	}
	envelope = decodeJSON(t, out)
	hints, _ := envelope["hints"].([]any)
	if len(hints) != 1 {
		t.Fatalf("hints = %v", envelope["hints"])
	}
	command, _ := hints[0].(map[string]any)["command"].(map[string]any)
	argv, _ := command["argv"].([]any)
	if len(argv) != 4 || argv[1] != "session" || argv[2] != "stop" {
		t.Fatalf("hint argv = %v", argv)
	}
}

// TestRoundsModuleIsCollectableStream 覆盖 `record rounds` 的 stream 形状与空集合文本。
func TestRoundsModuleIsCollectableStream(t *testing.T) {
	runner := &fakeRunner{}
	code, out, _ := runRecord(t, runnerDeps(runner), "record", "rounds", "login")
	if code != 0 || runner.roundsName == nil || *runner.roundsName != "login" {
		t.Fatalf("code=%d name=%v out=%s", code, runner.roundsName, out)
	}
	envelope := decodeJSON(t, out)
	if items, _ := envelope["data"].([]any); len(items) != 0 {
		t.Fatalf("empty rounds data = %v", envelope["data"])
	}
	runner.round = []definition.RecordRoundListItem{
		{ItemType: "round", Round: roundSummary("round-2", "stopped")},
		{ItemType: "round", Round: roundSummary("round-1", "aborted")},
	}
	code, out, _ = runRecord(t, runnerDeps(runner), "record", "rounds", "login", "--format", "ndjson")
	if code != 0 {
		t.Fatalf("ndjson code = %d", code)
	}
	if lines := strings.Count(strings.TrimSpace(out), "\n") + 1; lines != 4 {
		t.Fatalf("ndjson lines = %d: %s", lines, out)
	}
}

// TestStatusIsUnaryDataVersionTwo 覆盖 `record status` 的 v2 形状。
func TestStatusIsUnaryDataVersionTwo(t *testing.T) {
	runner := &fakeRunner{status: definition.RecordStatusData{
		Record:      summary("login"),
		ActiveRound: ptrRaw(roundSummary("round-1", "active")),
		LastRound:   ptrRaw(roundSummary("round-0", "stopped")),
	}}
	code, out, _ := runRecord(t, runnerDeps(runner), "record", "status", "login")
	if code != 0 {
		t.Fatalf("status code = %d (%s)", code, out)
	}
	envelope := decodeJSON(t, out)
	command, _ := envelope["command"].(map[string]any)
	if command["dataVersion"] != float64(2) {
		t.Fatalf("descriptor = %v", command)
	}
	data, _ := envelope["data"].(map[string]any)
	active, _ := data["activeRound"].(map[string]any)
	if active["id"] != "round-1" {
		t.Fatalf("activeRound = %v", data["activeRound"])
	}
}

// ptrRaw 返回值指针。
func ptrRaw(value definition.RoundSummary) *definition.RoundSummary { return &value }
