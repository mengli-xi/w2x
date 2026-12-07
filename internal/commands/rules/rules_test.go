package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/config/definition"
	"w2x/internal/protocol"
)

// fakeRunner 记录每次命令的输入并返回可编程输出。
type fakeRunner struct {
	applyInput  *definition.ApplyRulesInput
	addInput    *definition.AddRuleInput
	updateInput *definition.UpdateRuleInput
	removeInput *definition.RemoveRuleInput
	clearInput  *definition.ClearRulesInput
	resetInput  *definition.RecordRoundsInput
	listInput   *definition.ListRulesInput
	showInput   *definition.ShowRuleInput
	rebuilds    int

	mutation definition.RulesMutationData
	items    []definition.RuleItem
	rebuild  definition.RulesRebuildData
	warnings []protocol.Warning
	err      error
}

// ApplyRules 实现 Runner。
func (f *fakeRunner) ApplyRules(_ context.Context, input definition.ApplyRulesInput,
) (definition.RulesMutationData, []protocol.Warning, error) {
	f.applyInput = &input
	return f.mutation, f.warnings, f.err
}

// AddRule 实现 Runner。
func (f *fakeRunner) AddRule(_ context.Context, input definition.AddRuleInput,
) (definition.RulesMutationData, []protocol.Warning, error) {
	f.addInput = &input
	return f.mutation, f.warnings, f.err
}

// UpdateRule 实现 Runner。
func (f *fakeRunner) UpdateRule(_ context.Context, input definition.UpdateRuleInput,
) (definition.RulesMutationData, []protocol.Warning, error) {
	f.updateInput = &input
	return f.mutation, f.warnings, f.err
}

// RemoveRule 实现 Runner。
func (f *fakeRunner) RemoveRule(_ context.Context, input definition.RemoveRuleInput,
) (definition.RulesMutationData, []protocol.Warning, error) {
	f.removeInput = &input
	return f.mutation, f.warnings, f.err
}

// ClearRules 实现 Runner。
func (f *fakeRunner) ClearRules(_ context.Context, input definition.ClearRulesInput,
) (definition.RulesMutationData, []protocol.Warning, error) {
	f.clearInput = &input
	return f.mutation, f.warnings, f.err
}

// ResetRecordRules 实现 Runner。
func (f *fakeRunner) ResetRecordRules(_ context.Context, input definition.RecordRoundsInput,
) (definition.RulesMutationData, []protocol.Warning, error) {
	f.resetInput = &input
	return f.mutation, f.warnings, f.err
}

// ListRules 实现 Runner。
func (f *fakeRunner) ListRules(_ context.Context, input definition.ListRulesInput,
) ([]definition.RuleItem, []protocol.Warning, error) {
	f.listInput = &input
	return f.items, f.warnings, f.err
}

// ShowRule 实现 Runner。
func (f *fakeRunner) ShowRule(_ context.Context, input definition.ShowRuleInput,
) (definition.RuleItem, []protocol.Warning, error) {
	f.showInput = &input
	if len(f.items) == 0 {
		return definition.RuleItem{}, f.warnings, f.err
	}
	return f.items[0], f.warnings, f.err
}

// RebuildRules 实现 Runner。
func (f *fakeRunner) RebuildRules(context.Context) (definition.RulesRebuildData, []protocol.Warning, error) {
	f.rebuilds++
	return f.rebuild, f.warnings, f.err
}

// runnerDeps 返回注入固定 runner 的命令依赖。
func runnerDeps(runner Runner) Deps {
	return Deps{Resolve: func(context.Context) (Runner, error) { return runner, nil }}
}

// runRules 执行一次 CLI 调用。
func runRules(t *testing.T, deps Deps, args ...string) (int, string, string) {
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

// mutationData 构造一次 mutation 输出。
func mutationData(operation string) definition.RulesMutationData {
	return definition.RulesMutationData{
		Operation: operation, Scope: "session", Changed: true, Revision: 1, RuleCount: 1,
		Changes: definition.RuleChanges{Added: 1},
	}
}

// TestModuleContracts 锁定 descriptor、list 聚合策略与已注册 leaf。
func TestModuleContracts(t *testing.T) {
	modules := Modules(Deps{})
	ids := map[string]bool{}
	for _, module := range modules {
		ids[module.Descriptor.ID] = true
		version := 1
		if module.Descriptor.ID == "rules.list" || module.Descriptor.ID == "rules.show" {
			version = 2
		}
		if module.Descriptor.DataVersion != version {
			t.Fatalf("%s dataVersion = %d", module.Descriptor.ID, module.Descriptor.DataVersion)
		}
	}
	for _, expected := range []string{"rules.apply", "rules.add", "rules.update", "rules.remove",
		"rules.clear", "rules.reset", "rules.list", "rules.show", "rules.rebuild"} {
		if !ids[expected] {
			t.Fatalf("missing module %s", expected)
		}
	}
	list := ListModule(Deps{})
	if list.Collection == nil {
		t.Fatal("rules list must be a collectable stream")
	}
	if list.Collection.MaxItems != 256 || list.Collection.MaxBytes != 4*1024*1024 ||
		list.Collection.EmptyText != "No rules." || list.MaxItemBytes != 256*1024 {
		t.Fatalf("collection = %+v, maxItemBytes = %d", list.Collection, list.MaxItemBytes)
	}
	if Status := ShowModule(Deps{}); Status.Collection != nil {
		t.Fatal("rules show must stay unary")
	}
}

// TestHelpDoesNotResolveDependencies 校验 help 不触碰依赖。
func TestHelpDoesNotResolveDependencies(t *testing.T) {
	deps := Deps{Resolve: func(context.Context) (Runner, error) {
		t.Fatal("help must not resolve the runner")
		return nil, nil
	}}
	for _, args := range [][]string{{"rules", "add", "--help"}, {"rules", "apply", "--help"},
		{"rules", "rebuild", "--help"}, {"rules", "list", "--help"}} {
		code, stdout, stderr := runRules(t, deps, args...)
		if code != 0 || stderr != "" || stdout == "" {
			t.Fatalf("%v: code=%d stderr=%q", args, code, stderr)
		}
	}
}

// TestFlagsMapToUseCaseInputs 覆盖每个 leaf 的参数投影。
func TestFlagsMapToUseCaseInputs(t *testing.T) {
	runner := &fakeRunner{mutation: mutationData("apply"),
		items:   []definition.RuleItem{{Scope: "session", Revision: 1, Name: "ppe", Value: "v"}},
		rebuild: definition.RulesRebuildData{Operation: "rebuild", CheckedCount: 2, Verified: true}}
	deps := runnerDeps(runner)

	if code, _, stderr := runRules(t, deps, "rules", "apply", "rules.json", "--merge", "--record", "login"); code != 0 {
		t.Fatalf("apply: %d %s", code, stderr)
	}
	if runner.applyInput == nil || runner.applyInput.File != "rules.json" || !runner.applyInput.Merge ||
		runner.applyInput.RecordName == nil || *runner.applyInput.RecordName != "login" {
		t.Fatalf("apply input = %+v", runner.applyInput)
	}
	if code, _, stderr := runRules(t, deps, "rules", "add", "ppe", "*/api/* statusCode://500", "--record", "login"); code != 0 {
		t.Fatalf("add: %d %s", code, stderr)
	}
	if runner.addInput == nil || runner.addInput.Name != "ppe" ||
		runner.addInput.Rule != "*/api/* statusCode://500" || runner.addInput.RecordName == nil {
		t.Fatalf("add input = %+v", runner.addInput)
	}
	if code, _, stderr := runRules(t, deps, "rules", "update", "ppe", "value"); code != 0 {
		t.Fatalf("update: %d %s", code, stderr)
	}
	if runner.updateInput == nil || runner.updateInput.RecordName != nil {
		t.Fatalf("update input = %+v", runner.updateInput)
	}
	if code, _, stderr := runRules(t, deps, "rules", "remove", "ppe", "--record", "login"); code != 0 {
		t.Fatalf("remove: %d %s", code, stderr)
	}
	if runner.removeInput == nil || runner.removeInput.Name != "ppe" || runner.removeInput.RecordName == nil {
		t.Fatalf("remove input = %+v", runner.removeInput)
	}
	if code, _, stderr := runRules(t, deps, "rules", "clear", "--record="); code != 0 {
		t.Fatalf("clear: %d %s", code, stderr)
	}
	// `--record=` 必须原样传入（空串不是“没提供”），由用例层报 RECORD_NAME_INVALID。
	if runner.clearInput == nil || runner.clearInput.RecordName == nil || *runner.clearInput.RecordName != "" {
		t.Fatalf("clear input = %+v", runner.clearInput)
	}
	if code, _, stderr := runRules(t, deps, "rules", "list", "--record", "login"); code != 0 {
		t.Fatalf("list: %d %s", code, stderr)
	}
	if runner.listInput == nil || runner.listInput.RecordName == nil {
		t.Fatalf("list input = %+v", runner.listInput)
	}
	if code, _, stderr := runRules(t, deps, "rules", "show", "ppe", "--record", "login"); code != 0 {
		t.Fatalf("show: %d %s", code, stderr)
	}
	if runner.showInput == nil || runner.showInput.Name != "ppe" || runner.showInput.RecordName == nil {
		t.Fatalf("show input = %+v", runner.showInput)
	}
	if code, _, stderr := runRules(t, deps, "rules", "rebuild"); code != 0 || runner.rebuilds != 1 {
		t.Fatalf("rebuild: %d %s builds=%d", code, stderr, runner.rebuilds)
	}
}

// TestListRendersJSONNDJSONAndText 覆盖三种格式与多行 value。
func TestListRendersJSONNDJSONAndText(t *testing.T) {
	runner := &fakeRunner{items: []definition.RuleItem{
		{Scope: "session", Revision: 1, Name: "mock-login", Value: "line one\nline two"},
		{Scope: "record", RecordName: "login", Revision: 2, Name: "ppe", Value: "*/api/*"},
	}}
	deps := runnerDeps(runner)

	code, stdout, stderr := runRules(t, deps, "rules", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("json: %d %s", code, stderr)
	}
	envelope := decodeJSON(t, stdout)
	data := envelope["data"].([]any)
	if len(data) != 2 || data[0].(map[string]any)["value"] != "line one\nline two" {
		t.Fatalf("data = %v", data)
	}
	if envelope["command"].(map[string]any)["id"] != "rules.list" {
		t.Fatalf("command = %v", envelope["command"])
	}

	code, stdout, stderr = runRules(t, deps, "--format", "ndjson", "rules", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("ndjson: %d %s", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 4 {
		t.Fatalf("frames = %v", lines)
	}
	if decodeJSON(t, lines[0])["type"] != "start" || decodeJSON(t, lines[3])["type"] != "end" {
		t.Fatalf("frames = %v", lines)
	}

	code, stdout, stderr = runRules(t, deps, "--format", "text", "rules", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("text: %d %s", code, stderr)
	}
	if !strings.Contains(stdout, "Rule: mock-login") || !strings.Contains(stdout, "line one\nline two") {
		t.Fatalf("text = %q", stdout)
	}

	// 空 scope 是成功的空集合。
	empty := runnerDeps(&fakeRunner{})
	code, stdout, stderr = runRules(t, empty, "--format", "text", "rules", "list")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "No rules.") {
		t.Fatalf("empty text: %d %q %q", code, stdout, stderr)
	}
}

// TestUnaryTextOutputs 覆盖 mutation/show/rebuild 的 text 输出。
func TestUnaryTextOutputs(t *testing.T) {
	runner := &fakeRunner{mutation: mutationData("add"),
		items:   []definition.RuleItem{{Scope: "session", Revision: 1, Name: "ppe", Value: "v"}},
		rebuild: definition.RulesRebuildData{Operation: "rebuild", CheckedCount: 2, Verified: true}}
	deps := runnerDeps(runner)
	code, stdout, stderr := runRules(t, deps, "--format", "text", "rules", "add", "ppe", "v")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Rules add: changed") {
		t.Fatalf("add text: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runRules(t, deps, "--format", "text", "rules", "show", "ppe")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Rule: ppe") {
		t.Fatalf("show text: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runRules(t, deps, "--format", "text", "rules", "rebuild")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Rules rebuild: verified") {
		t.Fatalf("rebuild text: %d %q %q", code, stdout, stderr)
	}
}

// TestUsageErrors 覆盖未知选项、多余位置参数与 NDJSON unary。
func TestUsageErrors(t *testing.T) {
	deps := runnerDeps(&fakeRunner{})
	if code, _, stderr := runRules(t, deps, "rules", "apply", "--file", "rules.json"); code != 2 ||
		errorCode(t, stderr) != protocol.CodeUnknownOption {
		t.Fatalf("apply --file: %d %s", code, stderr)
	}
	if code, _, stderr := runRules(t, deps, "rules", "clear", "extra"); code != 2 ||
		errorCode(t, stderr) != protocol.CodeArgumentInvalid {
		t.Fatalf("clear extra: %d %s", code, stderr)
	}
	if code, _, stderr := runRules(t, deps, "--format", "ndjson", "rules", "show", "ppe"); code != 2 ||
		errorCode(t, stderr) != protocol.CodeFormatUnsupported {
		t.Fatalf("ndjson unary: %d %s", code, stderr)
	}
}

// TestItemLimitAppliesToEveryFormat 覆盖单 item 上限在三种格式下的一致行为。
//
// 三种格式计量的是“这一条实际输出的字节”：JSON/NDJSON 按 canonical JSON（控制字符会转义膨胀），
// text 按渲染后的文本。因此这里用一个三种格式都必然超限的 value。
func TestItemLimitAppliesToEveryFormat(t *testing.T) {
	runner := &fakeRunner{items: []definition.RuleItem{{Scope: "session", Revision: 1, Name: "control",
		Value: strings.Repeat("a", 300*1024)}}}
	deps := runnerDeps(runner)
	for _, format := range []string{"json", "ndjson", "text"} {
		code, stdout, stderr := runRules(t, deps, "--format", format, "rules", "list")
		if code != 2 {
			t.Fatalf("%s: code = %d stdout=%q", format, code, stdout)
		}
		// NDJSON 与 text 的失败终态写在 stdout，JSON 写在 stderr；三者的 code 必须一致。
		if haystack := stdout + stderr; !strings.Contains(haystack, protocol.CodeItemLimitExceeded) {
			t.Fatalf("%s: output = %q", format, haystack)
		}
	}
}

// TestItemLimitMeasuresCanonicalJSON 覆盖“JSON 转义膨胀也计入上限”的计量口径。
//
// 60 KiB 的控制字符在 text 下只有 60 KiB，但在 JSON/NDJSON 里每条会转义成 6 字节；只有按实际
// 输出计量才能挡住这种“看起来没超限”的输出。
func TestItemLimitMeasuresCanonicalJSON(t *testing.T) {
	const repeat = 60 * 1024
	runner := &fakeRunner{items: []definition.RuleItem{{Scope: "session", Revision: 1, Name: "control",
		Value: strings.Repeat("\u0001", repeat)}}}
	deps := runnerDeps(runner)
	for _, format := range []string{"json", "ndjson"} {
		code, stdout, stderr := runRules(t, deps, "--format", format, "rules", "list")
		if code != 2 || !strings.Contains(stderr+stdout, protocol.CodeItemLimitExceeded) {
			t.Fatalf("%s: code=%d out=%q err=%q", format, code, stdout, stderr)
		}
	}
	// text 计量的是渲染后的 60 KiB，不因 JSON 转义而膨胀。
	code, _, stderr := runRules(t, deps, "--format", "text", "rules", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("text: code=%d stderr=%q", code, stderr)
	}
}

// TestJSONCollectionLimitEmitsNDJSONHint 覆盖聚合上限与可执行的 hint argv。
func TestJSONCollectionLimitEmitsNDJSONHint(t *testing.T) {
	items := make([]definition.RuleItem, 0, 257)
	for index := 0; index < 257; index++ {
		items = append(items, definition.RuleItem{Scope: "session", Revision: 1,
			Name: fmt.Sprintf("r%03d", index), Value: "value"})
	}
	runner := &fakeRunner{items: items}
	deps := runnerDeps(runner)
	code, stdout, stderr := runRules(t, deps, "rules", "list", "--record", "login")
	if code != 2 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	envelope := decodeJSON(t, stderr)
	errorObject := envelope["error"].(map[string]any)
	if errorObject["code"] != protocol.CodeJSONLimitExceeded {
		t.Fatalf("error = %v", errorObject)
	}
	hints := envelope["hints"].([]any)
	hint := hints[0].(map[string]any)
	command := hint["command"].(map[string]any)
	argv := command["argv"].([]any)
	want := []string{"w2x", "rules", "list", "--record", "login", "--format", "ndjson"}
	if len(argv) != len(want) {
		t.Fatalf("argv = %v", argv)
	}
	for index := range want {
		if argv[index] != want[index] {
			t.Fatalf("argv = %v, want %v", argv, want)
		}
	}
}

// TestResetModulePassesRecordName 覆盖 `rules reset --record` 的参数与输出。
func TestResetModulePassesRecordName(t *testing.T) {
	runner := &fakeRunner{mutation: definition.RulesMutationData{
		Operation: "reset", Scope: "record", RecordName: "login", Changed: true,
		Revision: 3, RuleCount: 1,
	}}
	code, out, errOut := runRules(t, runnerDeps(runner), "rules", "reset", "--record", "login")
	if code != 0 || runner.resetInput == nil || runner.resetInput.Name != "login" {
		t.Fatalf("code=%d input=%+v stderr=%s", code, runner.resetInput, errOut)
	}
	if !strings.Contains(out, `"operation":"reset"`) || !strings.Contains(out, `"recordName":"login"`) {
		t.Fatalf("output = %s", out)
	}
	// `--record` 必填：缺失是 usage 错误。
	if code, _, _ := runRules(t, runnerDeps(runner), "rules", "reset", "login"); code != 2 {
		t.Fatalf("missing --record code = %d", code)
	}
}
