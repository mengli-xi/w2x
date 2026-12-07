package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"w2x/internal/protocol"
)

type result struct {
	code   int
	stdout string
	stderr string
}

func run(t *testing.T, ctx context.Context, env map[string]string, spec Spec, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(ctx, Env{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errb,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	}, args, spec)
	return result{code, out.String(), errb.String()}
}

func decode(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("not JSON: %q: %v", line, err)
	}
	return m
}

func errCode(t *testing.T, line string) string {
	t.Helper()
	e, _ := decode(t, line)["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

var echoDesc = protocol.Descriptor{ID: "demo.echo", DataVersion: 1}

// demoSpec 注册一个 unary 和一个 stream 的假命令，只用来测框架行为。
func demoSpec(stream func(ctx context.Context, out ItemSink) (StreamEnd, error)) Spec {
	return Spec{
		Groups: []Group{{Path: []string{"demo"}, Short: "Demo group"}},
		Modules: []Module{
			{
				Path: []string{"demo", "echo"}, Short: "Echo", Descriptor: echoDesc,
				Bind: func(cmd *cobra.Command) Handler {
					var upper bool
					cmd.Args = cobra.ExactArgs(1)
					cmd.Flags().BoolVar(&upper, "upper", false, "")
					return Handler{Unary: func(_ context.Context, args []string) (UnaryResult, error) {
						v := args[0]
						if upper {
							v = strings.ToUpper(v)
						}
						if v == "fail" {
							return UnaryResult{}, protocol.NewError(protocol.CategoryOperational, "DEMO_FAILED", "Demo failed", nil)
						}
						if v == "fail-hint" {
							return UnaryResult{}, protocol.NewError(protocol.CategoryOperational, "DEMO_FAILED", "Demo failed", nil).
								WithHints(protocol.Hint{
									Code: "DEMO_NEXT", Kind: protocol.HintNextStep, Message: "Try the demo again.",
									Command: &protocol.HintCommand{Argv: []string{"w2x", "demo", "echo", "a"}},
								})
						}
						if v == "boom" {
							return UnaryResult{}, errors.New("secret /path/leak")
						}
						return UnaryResult{Data: map[string]string{"value": v}, Text: "value: " + v}, nil
					}}
				},
			},
			{
				Path: []string{"demo", "watch"}, Short: "Watch", Descriptor: protocol.Descriptor{ID: "demo.watch", DataVersion: 1},
				Bind: func(*cobra.Command) Handler {
					return Handler{Prepare: func(context.Context, []string) (*PreparedObservation, error) {
						return &PreparedObservation{Run: phaseOf(stream)}, nil
					}}
				},
			},
		},
	}
}

// phaseOf 把一个只关心输出的测试函数包装成观察 stream 的等待阶段。
//
// 这些假命令没有真实准备动作，因此准备阶段直接成功返回；准备阶段的失败路径由 observation_test.go
// 的专门用例覆盖。
func phaseOf(stream func(ctx context.Context, out ItemSink) (StreamEnd, error)) ObservationPhase {
	return func(ctx context.Context, out ObservationSink) (StreamEnd, error) { return stream(ctx, out) }
}

func twoItems(_ context.Context, out ItemSink) (StreamEnd, error) {
	for _, s := range []string{"ready", "done"} {
		if err := out.Emit(map[string]string{"itemType": s}, s); err != nil {
			return StreamEnd{}, err
		}
	}
	return StreamEnd{}, nil
}

func TestHelpAndVersionHaveNoSideEffects(t *testing.T) {
	for _, args := range [][]string{{"--version"}, {"-V"}, {"--help"}, {"demo", "echo", "--help"}} {
		r := run(t, context.Background(), map[string]string{EnvFormat: "bogus"}, demoSpec(twoItems), args...)
		if r.code != 0 || r.stdout == "" || r.stderr != "" {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, r.code, r.stdout, r.stderr)
		}
	}
}

func TestPreDispatchErrors(t *testing.T) {
	cases := []struct {
		args []string
		code string
	}{
		{nil, protocol.CodeSubcommandRequired},
		{[]string{"nope"}, protocol.CodeUnknownCommand},
		{[]string{"demo"}, protocol.CodeSubcommandRequired},
		{[]string{"demo", "nope"}, protocol.CodeUnknownCommand},
		{[]string{"demo", "echo"}, protocol.CodeArgumentInvalid},
		{[]string{"demo", "echo", "a", "--bogus"}, protocol.CodeUnknownOption},
		{[]string{"--format", "yaml", "demo", "echo", "a"}, protocol.CodeFormatInvalid},
		{[]string{"--format", "ndjson", "--pretty", "demo", "watch"}, protocol.CodePrettyUnsupported},
	}
	for _, c := range cases {
		r := run(t, context.Background(), nil, demoSpec(twoItems), c.args...)
		if r.code != protocol.ExitUsage || r.stdout != "" {
			t.Errorf("%v: code=%d stdout=%q", c.args, r.code, r.stdout)
			continue
		}
		if got := errCode(t, r.stderr); got != c.code {
			t.Errorf("%v: code %s, want %s", c.args, got, c.code)
		}
	}
}

func TestErrorHintsAreSurfaced(t *testing.T) {
	// JSON：hints 在 envelope 顶层，error 对象本身不带 hints 字段。
	r := run(t, context.Background(), nil, demoSpec(twoItems), "demo", "echo", "fail-hint")
	env := decode(t, r.stderr)
	hints, ok := env["hints"].([]any)
	if r.code != protocol.ExitFailure || !ok || len(hints) != 1 {
		t.Fatalf("json hints: %+v", r)
	}
	if code := hints[0].(map[string]any)["code"]; code != "DEMO_NEXT" {
		t.Fatalf("json hint code = %v", code)
	}
	if _, leaked := env["error"].(map[string]any)["hints"]; leaked {
		t.Fatal("error object must not repeat hints")
	}

	// text：hints 以 Hint [code] 行输出到 stderr。
	r = run(t, context.Background(), nil, demoSpec(twoItems), "--format", "text", "demo", "echo", "fail-hint")
	if r.code != protocol.ExitFailure || !strings.Contains(r.stderr, "Hint [DEMO_NEXT]: Try the demo again.") {
		t.Fatalf("text hints: %+v", r)
	}

	// 没有 hints 时输出形状不变。
	r = run(t, context.Background(), nil, demoSpec(twoItems), "demo", "echo", "fail")
	if hints, ok := decode(t, r.stderr)["hints"].([]any); !ok || len(hints) != 0 {
		t.Fatalf("no hints: %+v", r)
	}
}

func TestStreamErrorHintsAreSurfaced(t *testing.T) {
	failing := func(context.Context, ItemSink) (StreamEnd, error) {
		herr := protocol.NewError(protocol.CategoryOperational, "DEMO_FAILED", "Demo failed", nil).
			WithHints(protocol.Hint{Code: "DEMO_NEXT", Kind: protocol.HintNextStep, Message: "Try again."})
		return StreamEnd{Hints: []protocol.Hint{{Code: "DEMO_OWN", Kind: protocol.HintDiagnostic, Message: "Own hint."}}}, herr
	}
	r := run(t, context.Background(), nil, demoSpec(failing), "demo", "watch")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	end := decode(t, lines[len(lines)-1])
	hints := end["hints"].([]any)
	if r.code != protocol.ExitFailure || len(hints) != 2 {
		t.Fatalf("stream hints: %+v", r)
	}
	if first := hints[0].(map[string]any)["code"]; first != "DEMO_OWN" {
		t.Fatalf("command hints must come first: %v", hints)
	}
	if second := hints[1].(map[string]any)["code"]; second != "DEMO_NEXT" {
		t.Fatalf("error hints must follow: %v", hints)
	}

	r = run(t, context.Background(), nil, demoSpec(failing), "--format", "text", "demo", "watch")
	if !strings.Contains(r.stdout, "Error [DEMO_FAILED]: Demo failed") {
		t.Fatalf("text failed end: %+v", r)
	}
}

func TestTextFormatErrorsAreText(t *testing.T) {
	r := run(t, context.Background(), nil, demoSpec(twoItems), "--format", "text", "--pretty", "demo", "echo", "a")
	if r.code != protocol.ExitUsage || !strings.HasPrefix(r.stderr, "Error [CLI_PRETTY_FORMAT_UNSUPPORTED]") {
		t.Fatalf("%+v", r)
	}
}

func TestGroupWithoutSubcommandHintsHelp(t *testing.T) {
	r := run(t, context.Background(), nil, demoSpec(twoItems), "demo")
	hints := decode(t, r.stderr)["hints"].([]any)
	argv := hints[0].(map[string]any)["command"].(map[string]any)["argv"].([]any)
	if strings.Join(toStrings(argv), " ") != "w2x demo --help" {
		t.Fatalf("hint argv = %v", argv)
	}
	if _, leaked := decode(t, r.stderr)["error"].(map[string]any)["details"].(map[string]any)["helpArgv"]; leaked {
		t.Fatal("helpArgv leaked into details")
	}
}

func TestUnaryFormats(t *testing.T) {
	r := run(t, context.Background(), nil, demoSpec(twoItems), "demo", "echo", "a<&>", "--upper")
	m := decode(t, r.stdout)
	if r.code != 0 || m["ok"] != true || m["data"].(map[string]any)["value"] != "A<&>" {
		t.Fatalf("json: %+v", r)
	}
	if !strings.Contains(r.stdout, "A<&>") {
		t.Fatal("HTML characters must not be escaped")
	}

	r = run(t, context.Background(), map[string]string{EnvFormat: "text"}, demoSpec(twoItems), "demo", "echo", "a")
	if r.stdout != "value: a\n" {
		t.Fatalf("text via env: %q", r.stdout)
	}

	// --format 优先于环境变量；合法的 --format 会忽略非法的 W2X_FORMAT。
	r = run(t, context.Background(), map[string]string{EnvFormat: "bogus"}, demoSpec(twoItems), "demo", "echo", "a", "--format", "json", "--pretty")
	if r.code != 0 || !strings.Contains(r.stdout, "\n  \"ok\": true") {
		t.Fatalf("flag precedence / pretty: %+v", r)
	}

	r = run(t, context.Background(), nil, demoSpec(twoItems), "--format", "ndjson", "demo", "echo", "a")
	if r.code != protocol.ExitUsage || errCode(t, r.stderr) != protocol.CodeFormatUnsupported {
		t.Fatalf("unary ndjson: %+v", r)
	}
}

func TestUnaryErrors(t *testing.T) {
	r := run(t, context.Background(), nil, demoSpec(twoItems), "demo", "echo", "fail")
	if r.code != protocol.ExitFailure || errCode(t, r.stderr) != "DEMO_FAILED" {
		t.Fatalf("typed error: %+v", r)
	}
	r = run(t, context.Background(), nil, demoSpec(twoItems), "demo", "echo", "boom")
	if r.code != protocol.ExitFailure || errCode(t, r.stderr) != protocol.CodeInternal || strings.Contains(r.stderr, "leak") {
		t.Fatalf("untyped error must become internal without leaking text: %+v", r)
	}
}

func TestStreamDefaultsToNDJSONAndRejectsJSON(t *testing.T) {
	r := run(t, context.Background(), nil, demoSpec(twoItems), "demo", "watch")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 4 {
		t.Fatalf("stream: %+v", r)
	}
	types := []string{}
	for _, l := range lines {
		types = append(types, decode(t, l)["type"].(string))
	}
	if strings.Join(types, ",") != "start,item,item,end" {
		t.Fatalf("frame order %v", types)
	}
	end := decode(t, lines[3])
	if end["ok"] != true || end["meta"].(map[string]any)["count"] != float64(2) {
		t.Fatalf("end frame %v", end)
	}

	for _, env := range []map[string]string{nil, {EnvFormat: "json"}} {
		args := []string{"demo", "watch"}
		if env == nil {
			args = append(args, "--format", "json")
		}
		r = run(t, context.Background(), env, demoSpec(twoItems), args...)
		if r.code != protocol.ExitUsage || errCode(t, r.stderr) != protocol.CodeFormatUnsupported || !strings.Contains(r.stderr, protocol.CodeUseNDJSON) {
			t.Fatalf("stream json (env=%v): %+v", env, r)
		}
	}
}

func TestStreamCancellationEndsWithSingleFailedEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	waitCancel := func(ctx context.Context, out ItemSink) (StreamEnd, error) {
		if err := out.Emit(map[string]string{"itemType": "ready"}, "ready"); err != nil {
			return StreamEnd{}, err
		}
		cancel()
		<-ctx.Done()
		return StreamEnd{}, ctx.Err()
	}
	r := run(t, ctx, nil, demoSpec(waitCancel), "demo", "watch")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	end := decode(t, lines[len(lines)-1])
	if r.code != protocol.ExitFailure || end["type"] != "end" || end["ok"] != false || errCode(t, lines[len(lines)-1]) != protocol.CodeCancelled {
		t.Fatalf("cancel: %+v", r)
	}
	if r.stderr != "" {
		t.Fatalf("failed stream must not repeat terminal error on stderr: %q", r.stderr)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestOutputFailureExitsOne(t *testing.T) {
	code := Run(context.Background(), Env{
		Stdin: strings.NewReader(""), Stdout: brokenWriter{}, Stderr: &bytes.Buffer{},
		LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"demo", "echo", "a"}, demoSpec(twoItems))
	if code != protocol.ExitFailure {
		t.Fatalf("code=%d", code)
	}
}

func TestRegistryRejectsBadModules(t *testing.T) {
	bad := []Spec{
		{Modules: []Module{{Path: []string{"x"}, Descriptor: echoDesc}}},
		{Modules: []Module{{Path: []string{"x"}, Descriptor: echoDesc, Bind: func(*cobra.Command) Handler { return Handler{} }}}},
		{Modules: []Module{demoSpec(twoItems).Modules[0], demoSpec(twoItems).Modules[0]}},
	}
	for i, s := range bad {
		r := run(t, context.Background(), nil, s, "x")
		if r.code != protocol.ExitFailure || errCode(t, r.stderr) != protocol.CodeInternal {
			t.Errorf("case %d: %+v", i, r)
		}
	}
}

func toStrings(v []any) []string {
	out := make([]string, len(v))
	for i, x := range v {
		out[i], _ = x.(string)
	}
	return out
}

// aliasSpec 注册一个带别名的 leaf，并复用 demo.echo 的 handler。
func aliasSpec(aliases []string) Spec {
	return Spec{
		Groups: []Group{{Path: []string{"demo"}, Short: "Demo group"}},
		Modules: []Module{
			{
				Path: []string{"demo", "echo"}, Aliases: aliases, Short: "Echo", Descriptor: echoDesc,
				Bind: func(cmd *cobra.Command) Handler {
					cmd.Args = cobra.ExactArgs(1)
					return Handler{Unary: func(_ context.Context, args []string) (UnaryResult, error) {
						return UnaryResult{Data: map[string]string{"value": args[0]}, Text: "value: " + args[0]}, nil
					}}
				},
			},
		},
	}
}

// TestAliasesExecuteAndShowInHelp 校验别名的执行、help 可见性与 canonical descriptor。
func TestAliasesExecuteAndShowInHelp(t *testing.T) {
	spec := aliasSpec([]string{"say"})
	r := run(t, context.Background(), nil, spec, "demo", "say", "hello")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("alias run: %+v", r)
	}
	envelope := decode(t, r.stdout)
	if envelope["command"].(map[string]any)["id"] != "demo.echo" {
		t.Fatalf("alias must keep the canonical command id: %v", envelope["command"])
	}

	// help 必须列出别名，否则 Agent 从 `--help` 学到的主路径与别名不一致。
	help := run(t, context.Background(), nil, spec, "demo", "echo", "--help")
	if help.code != 0 || !strings.Contains(help.stdout, "say") {
		t.Fatalf("alias is missing from help: %+v", help)
	}
}

// TestAliasesConflictsFailClosed 校验别名与主路径/其它别名/命令组冲突时整体失败。
func TestAliasesConflictsFailClosed(t *testing.T) {
	conflicting := []Spec{
		// 同一父级下别名与另一个模块的主路径同名。
		{
			Modules: []Module{
				aliasSpec([]string{"watch"}).Modules[0],
				{
					Path: []string{"demo", "watch"}, Short: "Watch", Descriptor: protocol.Descriptor{ID: "demo.watch", DataVersion: 1},
					Bind: func(*cobra.Command) Handler {
						return Handler{Unary: func(context.Context, []string) (UnaryResult, error) { return UnaryResult{}, nil }}
					},
				},
			},
		},
		// 别名与同一 leaf 的主路径同名。
		{Modules: []Module{aliasSpec([]string{"echo"}).Modules[0]}},
		// 别名与后续创建的中间命令组同名。
		{
			Modules: []Module{
				{
					Path: []string{"demo", "echo"}, Aliases: []string{"inner"}, Descriptor: echoDesc,
					Bind: func(*cobra.Command) Handler {
						return Handler{Unary: func(context.Context, []string) (UnaryResult, error) { return UnaryResult{}, nil }}
					},
				},
				{
					Path: []string{"demo", "inner", "leaf"}, Descriptor: protocol.Descriptor{ID: "demo.inner.leaf", DataVersion: 1},
					Bind: func(*cobra.Command) Handler {
						return Handler{Unary: func(context.Context, []string) (UnaryResult, error) { return UnaryResult{}, nil }}
					},
				},
			},
		},
		// 空别名或含空白的别名不是命令名。
		{Modules: []Module{aliasSpec([]string{""}).Modules[0]}},
		{Modules: []Module{aliasSpec([]string{"two words"}).Modules[0]}},
	}
	for i, spec := range conflicting {
		r := run(t, context.Background(), nil, spec, "demo", "echo", "x")
		if r.code != protocol.ExitFailure || errCode(t, r.stderr) != protocol.CodeInternal {
			t.Errorf("case %d: %+v", i, r)
		}
	}
}

// TestCollectionLimitHintKeepsScopeFlags 校验聚合超限的 NDJSON hint 保留作用域 flag。
//
// 丢掉 flag 的 hint 会变成另一条命令（Session 作用域而不是 Record 作用域），Agent 直接执行就会
// 拿到错误的数据集。
func TestCollectionLimitHintKeepsScopeFlags(t *testing.T) {
	spec := Spec{
		Modules: []Module{
			{
				Path:       []string{"demo", "items"},
				Descriptor: protocol.Descriptor{ID: "demo.items", DataVersion: 1},
				Collection: &CollectionPolicy{MaxItems: 1, MaxBytes: 1024, EmptyText: "none"},
				Bind: func(cmd *cobra.Command) Handler {
					var scope string
					cmd.Flags().StringVar(&scope, "record", "", "")
					return Handler{
						Stream: func(_ context.Context, _ []string, out ItemSink) (StreamEnd, error) {
							for _, name := range []string{"a", "b"} {
								if err := out.Emit(map[string]string{"name": name}, name); err != nil {
									return StreamEnd{}, err
								}
							}
							return StreamEnd{}, nil
						},
						RerunArgv: func() []string {
							if !cmd.Flags().Changed("record") {
								return nil
							}
							return []string{"--record", scope}
						},
					}
				},
			},
		},
	}
	r := run(t, context.Background(), nil, spec, "demo", "items", "--record", "login")
	if r.code != protocol.ExitUsage || errCode(t, r.stderr) != protocol.CodeJSONLimitExceeded {
		t.Fatalf("result = %+v", r)
	}
	envelope := decode(t, r.stderr)
	hints := envelope["hints"].([]any)
	command := hints[0].(map[string]any)["command"].(map[string]any)
	argv := toStrings(command["argv"].([]any))
	want := []string{"w2x", "demo", "items", "--record", "login", "--format", "ndjson"}
	if len(argv) != len(want) {
		t.Fatalf("argv = %v", argv)
	}
	for index := range want {
		if argv[index] != want[index] {
			t.Fatalf("argv = %v, want %v", argv, want)
		}
	}
}
