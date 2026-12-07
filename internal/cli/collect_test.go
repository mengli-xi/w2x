package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"w2x/internal/protocol"
)

// collectSpec 注册一个可收集 stream 假命令。
//
// items 由调用方给出，行为与 `session list` 同构：命令只产 item 和终态注解，格式由框架决定。
func collectSpec(items []string, end StreamEnd, policy *CollectionPolicy, maxItemBytes int) Spec {
	return Spec{
		Groups: []Group{{Path: []string{"demo"}, Short: "Demo group"}},
		Modules: []Module{{
			Path:         []string{"demo", "collect"},
			Short:        "Collect",
			Descriptor:   protocol.Descriptor{ID: "demo.collect", DataVersion: 1},
			Collection:   policy,
			MaxItemBytes: maxItemBytes,
			Bind: func(*cobra.Command) Handler {
				return Handler{Stream: func(_ context.Context, _ []string, out ItemSink) (StreamEnd, error) {
					for _, item := range items {
						if err := out.Emit(map[string]string{"id": item}, "item: "+item); err != nil {
							return StreamEnd{}, err
						}
					}
					return end, nil
				}}
			},
		}},
	}
}

// defaultPolicy 是普通上限，够覆盖成功路径。
func defaultPolicy() *CollectionPolicy {
	return &CollectionPolicy{MaxItems: 3, MaxBytes: 4096, EmptyText: "No demo items."}
}

// parsePlan 用真实 dispatch parser 解析 argv（不含程序名），返回选中的模块与 effective format。
//
// hint 的 argv 必须能被同一条解析路径接受；这是 round-trip 的判定标准，不能用字符串比较代替。
func parsePlan(t *testing.T, spec Spec, args []string) (*Module, protocol.Format) {
	t.Helper()
	root, flags, selected, err := build(Env{LookupEnv: func(string) (string, bool) { return "", false }}, spec)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	if *selected == nil {
		t.Fatalf("parse %v selected no command", args)
	}
	format, ferr := decideFormat(flags.format, flags.formatSet, flags.pretty,
		Env{LookupEnv: func(string) (string, bool) { return "", false }}, kindOf((*selected).handler))
	if ferr != nil {
		t.Fatalf("parse %v format: %v", args, ferr)
	}
	return (*selected).module, format
}

// TestCollectDefaultsToJSONArray 校验可收集 stream 的默认格式与聚合形状。
func TestCollectDefaultsToJSONArray(t *testing.T) {
	spec := collectSpec([]string{"a", "b"}, StreamEnd{Hints: []protocol.Hint{{
		Code: "DEMO_EMPTY", Kind: protocol.HintNextStep, Message: "none",
	}}}, defaultPolicy(), 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("collect json: %+v", r)
	}
	envelope := decode(t, r.stdout)
	data, ok := envelope["data"].([]any)
	if !ok || len(data) != 2 {
		t.Fatalf("data = %v", envelope["data"])
	}
	if data[0].(map[string]any)["id"] != "a" || data[1].(map[string]any)["id"] != "b" {
		t.Fatalf("data order = %v", data)
	}
	meta := envelope["meta"].(map[string]any)
	if meta["count"] != float64(2) || meta["partial"] != false {
		t.Fatalf("meta = %v", meta)
	}
	if len(envelope["hints"].([]any)) != 1 {
		t.Fatalf("outer hints = %v", envelope["hints"])
	}
}

// TestCollectEmptyCollectionIsSuccess 校验空集合在三种格式下都是完整成功结果。
func TestCollectEmptyCollectionIsSuccess(t *testing.T) {
	spec := collectSpec(nil, StreamEnd{}, defaultPolicy(), 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect")
	envelope := decode(t, r.stdout)
	if r.code != 0 || len(envelope["data"].([]any)) != 0 || envelope["meta"].(map[string]any)["count"] != float64(0) {
		t.Fatalf("empty json: %+v", r)
	}

	r = run(t, context.Background(), nil, spec, "demo", "collect", "--format", "ndjson")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 2 {
		t.Fatalf("empty ndjson must be start+end only: %+v", r)
	}
	if decode(t, lines[0])["type"] != "start" || decode(t, lines[1])["type"] != "end" {
		t.Fatalf("empty ndjson frames: %v", lines)
	}

	r = run(t, context.Background(), nil, spec, "demo", "collect", "--format", "text")
	if r.code != 0 || r.stdout != "No demo items.\n" {
		t.Fatalf("empty text: %+v", r)
	}
}

// TestCollectTextRendersItemsAndAnnotations 校验 text 逐项渲染并跟随外层注解。
func TestCollectTextRendersItemsAndAnnotations(t *testing.T) {
	spec := collectSpec([]string{"a"}, StreamEnd{Hints: []protocol.Hint{{
		Code: "DEMO_NEXT", Kind: protocol.HintNextStep, Message: "do next",
	}}}, defaultPolicy(), 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect", "--format", "text")
	if r.code != 0 || r.stdout != "item: a\nHint [DEMO_NEXT]: do next\n" {
		t.Fatalf("text: %+v", r)
	}
}

// TestCollectNDJSONStreamsItems 校验 NDJSON 的 start/item/end 与 count。
func TestCollectNDJSONStreamsItems(t *testing.T) {
	spec := collectSpec([]string{"a", "b"}, StreamEnd{}, defaultPolicy(), 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect", "--format", "ndjson")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 4 {
		t.Fatalf("ndjson: %+v", r)
	}
	types := []string{}
	for _, line := range lines {
		types = append(types, decode(t, line)["type"].(string))
	}
	if strings.Join(types, ",") != "start,item,item,end" {
		t.Fatalf("frames = %v", types)
	}
	end := decode(t, lines[3])
	meta := end["meta"].(map[string]any)
	if end["ok"] != true || meta["count"] != float64(2) || meta["partial"] != false ||
		meta["itemStreamComplete"] != true {
		t.Fatalf("end = %v", end)
	}
}

// TestCollectJSONItemLimit 校验 maxItems 超限是 usage 错误并带 NDJSON 重跑 hint。
func TestCollectJSONItemLimit(t *testing.T) {
	policy := &CollectionPolicy{MaxItems: 2, MaxBytes: 4096}
	spec := collectSpec([]string{"a", "b", "c"}, StreamEnd{}, policy, 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect")
	if r.code != protocol.ExitUsage || r.stdout != "" {
		t.Fatalf("items limit: %+v", r)
	}
	envelope := decode(t, r.stderr)
	errObject := envelope["error"].(map[string]any)
	if errObject["code"] != protocol.CodeJSONLimitExceeded || errObject["category"] != "usage" {
		t.Fatalf("error = %v", errObject)
	}
	details := errObject["details"].(map[string]any)
	if details["limitKind"] != limitKindItems || details["limit"] != float64(2) ||
		details["processedCount"] != float64(3) || details["bufferedItemCount"] != float64(2) {
		t.Fatalf("details = %v", details)
	}
	hints := envelope["hints"].([]any)
	if len(hints) != 1 {
		t.Fatalf("hints = %v", hints)
	}
	hint := hints[0].(map[string]any)
	if hint["code"] != protocol.CodeUseNDJSON || hint["kind"] != string(protocol.HintRecovery) {
		t.Fatalf("hint = %v", hint)
	}
	argv := toStrings(hint["command"].(map[string]any)["argv"].([]any))
	if strings.Join(argv, " ") != "w2x demo collect --format ndjson" {
		t.Fatalf("argv = %v", argv)
	}
	module, format := parsePlan(t, spec, argv[1:])
	if module.Descriptor.ID != "demo.collect" || format != protocol.FormatNDJSON {
		t.Fatalf("rerun argv parsed to %q/%q", module.Descriptor.ID, format)
	}
}

// TestCollectJSONByteLimit 校验 maxBytes 超限与 limitKind。
func TestCollectJSONByteLimit(t *testing.T) {
	policy := &CollectionPolicy{MaxItems: 10, MaxBytes: 150}
	spec := collectSpec([]string{"a", "b", "c"}, StreamEnd{}, policy, 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect")
	if r.code != protocol.ExitUsage {
		t.Fatalf("bytes limit: %+v", r)
	}
	envelope := decode(t, r.stderr)
	details := envelope["error"].(map[string]any)["details"].(map[string]any)
	if details["limitKind"] != limitKindBytes || details["limit"] != float64(150) {
		t.Fatalf("details = %v", details)
	}
	if _, ok := details["bytes"]; !ok {
		t.Fatalf("byte limit must report bytes: %v", details)
	}
	if len(envelope["hints"].([]any)) != 1 {
		t.Fatalf("hints = %v", envelope["hints"])
	}
}

// TestCollectItemLimitIsFormatIndependent 校验单 item 超限在 JSON/NDJSON 下的行为。
func TestCollectItemLimitIsFormatIndependent(t *testing.T) {
	spec := collectSpec([]string{"a", "b"}, StreamEnd{}, defaultPolicy(), 8)
	r := run(t, context.Background(), nil, spec, "demo", "collect")
	if r.code != protocol.ExitUsage {
		t.Fatalf("item limit json: %+v", r)
	}
	envelope := decode(t, r.stderr)
	errObject := envelope["error"].(map[string]any)
	if errObject["code"] != protocol.CodeItemLimitExceeded || errObject["details"].(map[string]any)["index"] != float64(0) {
		t.Fatalf("error = %v", errObject)
	}
	if len(envelope["hints"].([]any)) != 0 {
		t.Fatalf("item limit must not suggest another format: %v", envelope["hints"])
	}

	r = run(t, context.Background(), nil, spec, "demo", "collect", "--format", "ndjson")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != protocol.ExitUsage || len(lines) != 2 {
		t.Fatalf("item limit ndjson: %+v", r)
	}
	end := decode(t, lines[len(lines)-1])
	if end["ok"] != false || end["meta"].(map[string]any)["failurePhase"] != "validation" {
		t.Fatalf("failed end = %v", end)
	}
	if end["meta"].(map[string]any)["count"] != float64(0) {
		t.Fatalf("rejected item must not be counted: %v", end["meta"])
	}
}

// TestCollectRejectsInvalidPolicy 校验注册期校验覆盖聚合策略。
func TestCollectRejectsInvalidPolicy(t *testing.T) {
	bad := []Spec{
		collectSpec(nil, StreamEnd{}, &CollectionPolicy{MaxItems: 0, MaxBytes: 1}, 0),
		collectSpec(nil, StreamEnd{}, &CollectionPolicy{MaxItems: 1, MaxBytes: 0}, 0),
		collectSpec(nil, StreamEnd{}, defaultPolicy(), -1),
	}
	for i, spec := range bad {
		r := run(t, context.Background(), nil, spec, "demo", "collect")
		if r.code != protocol.ExitFailure || errCode(t, r.stderr) != protocol.CodeInternal {
			t.Errorf("case %d: %+v", i, r)
		}
	}
	// 声明了 collection 却不是 stream 的命令同样必须被拒绝。
	notStream := Spec{Modules: []Module{{
		Path: []string{"demo", "echo"}, Descriptor: echoDesc, Collection: defaultPolicy(),
		Bind: func(*cobra.Command) Handler {
			return Handler{Unary: func(context.Context, []string) (UnaryResult, error) {
				return UnaryResult{Data: map[string]string{}, Text: "x"}, nil
			}}
		},
	}}}
	r := run(t, context.Background(), nil, notStream, "demo", "echo")
	if r.code != protocol.ExitFailure || errCode(t, r.stderr) != protocol.CodeInternal {
		t.Fatalf("non-stream collection: %+v", r)
	}
}

// TestCollectAcceptsPrettyAndRejectsItForNDJSON 校验 --pretty 只在 JSON 下有效。
func TestCollectAcceptsPrettyAndRejectsItForNDJSON(t *testing.T) {
	spec := collectSpec([]string{"a"}, StreamEnd{}, defaultPolicy(), 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect", "--pretty")
	if r.code != 0 || !strings.Contains(r.stdout, "\n  \"ok\": true") {
		t.Fatalf("pretty json: %+v", r)
	}
	r = run(t, context.Background(), nil, spec, "demo", "collect", "--format", "ndjson", "--pretty")
	if r.code != protocol.ExitUsage || errCode(t, r.stderr) != protocol.CodePrettyUnsupported {
		t.Fatalf("pretty ndjson: %+v", r)
	}
}

// TestObservedStreamStillRejectsJSON 校验框架扩展没有改变观察 stream 的格式策略。
func TestObservedStreamStillRejectsJSON(t *testing.T) {
	spec := demoSpec(twoItems)
	for _, args := range [][]string{{"demo", "watch", "--format", "json"}, {"demo", "watch"}} {
		if args[len(args)-1] == "watch" {
			// 未显式给格式时必须默认 NDJSON 并成功。
			r := run(t, context.Background(), nil, spec, args...)
			if r.code != 0 || !strings.HasPrefix(strings.TrimSpace(r.stdout), `{"protocolVersion":1,"type":"start"`) {
				t.Fatalf("observed stream default: %+v", r)
			}
			continue
		}
		r := run(t, context.Background(), nil, spec, args...)
		if r.code != protocol.ExitUsage || errCode(t, r.stderr) != protocol.CodeFormatUnsupported {
			t.Fatalf("observed stream json: %+v", r)
		}
	}
}

// TestCollectJSONEnvelopeByteLimitIncludesAnnotations 校验终态注解也计入 maxBytes。
func TestCollectJSONEnvelopeByteLimitIncludesAnnotations(t *testing.T) {
	policy := &CollectionPolicy{MaxItems: 10, MaxBytes: 400}
	long := strings.Repeat("x", 120)
	spec := collectSpec([]string{"a"}, StreamEnd{Warnings: []protocol.Warning{{
		Code: "DEMO_WARNING", Message: long, Details: protocol.Object{"extra": long},
	}}}, policy, 0)
	r := run(t, context.Background(), nil, spec, "demo", "collect")
	if r.code != protocol.ExitUsage {
		t.Fatalf("annotation bytes: %+v", r)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(r.stderr), &envelope); err != nil {
		t.Fatalf("stderr not JSON: %q", r.stderr)
	}
	details := envelope["error"].(map[string]any)["details"].(map[string]any)
	if details["limitKind"] != limitKindBytes {
		t.Fatalf("details = %v", details)
	}
}
