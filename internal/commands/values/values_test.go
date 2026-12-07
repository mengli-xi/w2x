package values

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
	addInput    *definition.AddValueInput
	updateInput *definition.UpdateValueInput
	removeInput *definition.RemoveValueInput
	listInput   *definition.ListValuesInput
	showInput   *definition.ShowValueInput

	mutation definition.ValueMutationData
	items    []definition.ValueSummary
	show     definition.ValueShowData
	warnings []protocol.Warning
	err      error
}

// AddValue 实现 Runner。
func (f *fakeRunner) AddValue(_ context.Context, input definition.AddValueInput,
) (definition.ValueMutationData, []protocol.Warning, error) {
	f.addInput = &input
	return f.mutation, f.warnings, f.err
}

// UpdateValue 实现 Runner。
func (f *fakeRunner) UpdateValue(_ context.Context, input definition.UpdateValueInput,
) (definition.ValueMutationData, []protocol.Warning, error) {
	f.updateInput = &input
	return f.mutation, f.warnings, f.err
}

// RemoveValue 实现 Runner。
func (f *fakeRunner) RemoveValue(_ context.Context, input definition.RemoveValueInput,
) (definition.ValueMutationData, []protocol.Warning, error) {
	f.removeInput = &input
	return f.mutation, f.warnings, f.err
}

// ListValues 实现 Runner。
func (f *fakeRunner) ListValues(_ context.Context, input definition.ListValuesInput,
) ([]definition.ValueSummary, []protocol.Warning, error) {
	f.listInput = &input
	return f.items, f.warnings, f.err
}

// ShowValue 实现 Runner。
func (f *fakeRunner) ShowValue(_ context.Context, input definition.ShowValueInput,
) (definition.ValueShowData, []protocol.Warning, error) {
	f.showInput = &input
	return f.show, f.warnings, f.err
}

// runnerDeps 返回注入固定 runner 的命令依赖。
func runnerDeps(runner Runner) Deps {
	return Deps{Resolve: func(context.Context) (Runner, error) { return runner, nil }}
}

// runValues 执行一次 CLI 调用。
func runValues(t *testing.T, deps Deps, args ...string) (int, string, string) {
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

// summary 构造一条 Value summary。
func summary(name, recordName string) definition.ValueSummary {
	reference := "{w2x:session:" + name + "}"
	scope := "session"
	if recordName != "" {
		scope = "record"
		reference = "{w2x:record:" + recordName + ":" + name + "}"
	}
	return definition.ValueSummary{
		Scope: scope, RecordName: recordName, Revision: 1, Name: name, Reference: reference,
		Bytes: 5, Digest: strings.Repeat("a", 64), UpdatedAt: "2026-01-01T00:00:00.000Z",
	}
}

// mutationData 构造一次 mutation 输出。
func mutationData(operation, name string) definition.ValueMutationData {
	return definition.ValueMutationData{
		Operation: operation, Scope: "session", Changed: true, Revision: 1, ValueCount: 1,
		Name: name, Reference: "{w2x:session:" + name + "}", Bytes: 5,
		Digest: strings.Repeat("a", 64), UpdatedAt: "2026-01-01T00:00:00.000Z",
	}
}

// TestModuleContracts 锁定五个 leaf 与 list 聚合策略。
func TestModuleContracts(t *testing.T) {
	ids := map[string]bool{}
	for _, module := range Modules(Deps{}) {
		ids[module.Descriptor.ID] = true
		if module.Descriptor.DataVersion != 1 {
			t.Fatalf("%s dataVersion = %d", module.Descriptor.ID, module.Descriptor.DataVersion)
		}
	}
	for _, expected := range []string{"values.add", "values.update", "values.remove", "values.list", "values.show"} {
		if !ids[expected] {
			t.Fatalf("missing module %s", expected)
		}
	}
	for _, deferred := range []string{"values.apply", "values.clear", "values.reset", "values.rebuild"} {
		if ids[deferred] {
			t.Fatalf("%s belongs to a deferred scope and must not be registered", deferred)
		}
	}
	list := ListModule(Deps{})
	if list.Collection == nil || list.Collection.MaxItems != 256 || list.Collection.MaxBytes != 4*1024*1024 ||
		list.Collection.EmptyText != "No values." || list.MaxItemBytes != 64*1024 {
		t.Fatalf("collection = %+v, maxItemBytes = %d", list.Collection, list.MaxItemBytes)
	}
}

// TestFlagsMapToUseCaseInputs 覆盖 positional/--file/--record 的投影。
func TestFlagsMapToUseCaseInputs(t *testing.T) {
	runner := &fakeRunner{mutation: mutationData("add", "payload"),
		items: []definition.ValueSummary{summary("payload", "")},
		show:  definition.ValueShowData{ValueSummary: summary("payload", ""), Value: "secret"}}
	deps := runnerDeps(runner)

	if code, _, stderr := runValues(t, deps, "values", "add", "payload", "--file", "/tmp/payload.json", "--record", "login"); code != 0 {
		t.Fatalf("add: %d %s", code, stderr)
	}
	if runner.addInput == nil || runner.addInput.Name != "payload" || runner.addInput.Content.File == nil ||
		*runner.addInput.Content.File != "/tmp/payload.json" || runner.addInput.Content.Value != nil ||
		runner.addInput.RecordName == nil || *runner.addInput.RecordName != "login" {
		t.Fatalf("add input = %+v", runner.addInput)
	}
	if code, _, stderr := runValues(t, deps, "values", "update", "payload", `{"ok":true}`); code != 0 {
		t.Fatalf("update: %d %s", code, stderr)
	}
	if runner.updateInput == nil || runner.updateInput.Content.Value == nil ||
		*runner.updateInput.Content.Value != `{"ok":true}` || runner.updateInput.RecordName != nil {
		t.Fatalf("update input = %+v", runner.updateInput)
	}
	// 空值也是显式 positional 输入，不能退化成“没提供”。
	if code, _, stderr := runValues(t, deps, "values", "update", "payload", ""); code != 0 {
		t.Fatalf("empty update: %d %s", code, stderr)
	}
	if runner.updateInput.Content.Value == nil || *runner.updateInput.Content.Value != "" {
		t.Fatalf("empty update input = %+v", runner.updateInput)
	}
	if code, _, stderr := runValues(t, deps, "values", "remove", "payload", "--record", "login"); code != 0 {
		t.Fatalf("remove: %d %s", code, stderr)
	}
	if runner.removeInput == nil || runner.removeInput.RecordName == nil {
		t.Fatalf("remove input = %+v", runner.removeInput)
	}
	if code, _, stderr := runValues(t, deps, "values", "list", "--record", "login"); code != 0 {
		t.Fatalf("list: %d %s", code, stderr)
	}
	if runner.listInput == nil || runner.listInput.RecordName == nil {
		t.Fatalf("list input = %+v", runner.listInput)
	}
	if code, _, stderr := runValues(t, deps, "values", "show", "payload", "--record", "login"); code != 0 {
		t.Fatalf("show: %d %s", code, stderr)
	}
	if runner.showInput == nil || runner.showInput.Name != "payload" || runner.showInput.RecordName == nil {
		t.Fatalf("show input = %+v", runner.showInput)
	}
}

// TestListRendersThreeFormatsWithoutContent 覆盖 list 的三种格式（不暴露正文）。
func TestListRendersThreeFormatsWithoutContent(t *testing.T) {
	runner := &fakeRunner{items: []definition.ValueSummary{summary("a", ""), summary("b", "login")}}
	deps := runnerDeps(runner)
	code, stdout, stderr := runValues(t, deps, "values", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("json: %d %s", code, stderr)
	}
	envelope := decodeJSON(t, stdout)
	data := envelope["data"].([]any)
	if len(data) != 2 || data[0].(map[string]any)["reference"] != "{w2x:session:a}" {
		t.Fatalf("data = %v", data)
	}
	code, stdout, stderr = runValues(t, deps, "--format", "ndjson", "values", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("ndjson: %d %s", code, stderr)
	}
	if lines := strings.Split(strings.TrimSpace(stdout), "\n"); len(lines) != 4 {
		t.Fatalf("frames = %v", lines)
	}
	code, stdout, stderr = runValues(t, deps, "--format", "text", "values", "list")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Reference: {w2x:session:a}") {
		t.Fatalf("text: %d %q %q", code, stdout, stderr)
	}
	// 空 scope 是成功的空集合。
	code, stdout, stderr = runValues(t, runnerDeps(&fakeRunner{}), "--format", "text", "values", "list")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "No values.") {
		t.Fatalf("empty: %d %q %q", code, stdout, stderr)
	}
}

// TestUnaryTextOutputs 覆盖 mutation/show 的 text 与格式限制。
func TestUnaryTextOutputs(t *testing.T) {
	runner := &fakeRunner{
		mutation: mutationData("add", "payload"),
		show:     definition.ValueShowData{ValueSummary: summary("payload", ""), Value: "secret-content"},
	}
	deps := runnerDeps(runner)
	code, stdout, stderr := runValues(t, deps, "--format", "text", "values", "add", "payload", "value")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Values add: changed") ||
		!strings.Contains(stdout, "Reference: {w2x:session:payload}") {
		t.Fatalf("add text: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runValues(t, deps, "--format", "text", "values", "show", "payload")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Value:\nsecret-content") {
		t.Fatalf("show text: %d %q %q", code, stdout, stderr)
	}
	code, _, stderr = runValues(t, deps, "--format", "ndjson", "values", "show", "payload")
	if code != 2 || errorCode(t, stderr) != protocol.CodeFormatUnsupported {
		t.Fatalf("ndjson unary: %d %s", code, stderr)
	}
}

// TestInputSourceErrorsAreUsage 覆盖“二选一”在两个 leaf 上的 usage 错误。
func TestInputSourceErrorsAreUsage(t *testing.T) {
	runner := &fakeRunner{err: protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid,
		"exactly one", protocol.Object{"argument": "value|file"})}
	deps := runnerDeps(runner)
	// 缺少输入时命令层不拦截，交给用例层给出稳定的 argument 细节。
	code, _, stderr := runValues(t, deps, "values", "add", "payload")
	if code != 2 || errorCode(t, stderr) != protocol.CodeArgumentInvalid {
		t.Fatalf("missing input: %d %s", code, stderr)
	}
	// 多余位置参数由框架拒绝。
	code, _, stderr = runValues(t, deps, "values", "add", "payload", "value", "extra")
	if code != 2 || errorCode(t, stderr) != protocol.CodeArgumentInvalid {
		t.Fatalf("extra args: %d %s", code, stderr)
	}
}

// TestListJSONLimitKeepsRecordScope 覆盖聚合超限 hint 保留 --record。
func TestListJSONLimitKeepsRecordScope(t *testing.T) {
	items := make([]definition.ValueSummary, 0, 257)
	for index := 0; index < 257; index++ {
		items = append(items, summary(strings.Repeat("a", 1)+string(rune('a'+index%26)), ""))
	}
	code, stdout, stderr := runValues(t, runnerDeps(&fakeRunner{items: items}), "values", "list", "--record", "login")
	if code != 2 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	envelope := decodeJSON(t, stderr)
	hints := envelope["hints"].([]any)
	argv := hints[0].(map[string]any)["command"].(map[string]any)["argv"].([]any)
	want := []string{"w2x", "values", "list", "--record", "login", "--format", "ndjson"}
	if len(argv) != len(want) {
		t.Fatalf("argv = %v", argv)
	}
	for index := range want {
		if argv[index] != want[index] {
			t.Fatalf("argv = %v, want %v", argv, want)
		}
	}
}
