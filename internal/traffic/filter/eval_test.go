package filter

import (
	"context"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
)

// testFields 是求值用的假 Fields 实现：未显式给出的字段一律不可用。
//
// 默认不可用是刻意的：测试必须显式声明「这个字段有完整内容」，否则会把「没准备数据」
// 误当成「查过且为空」。
type testFields map[Field]FieldValue

// FieldValue 实现 Fields。
func (f testFields) FieldValue(field Field) FieldValue {
	if value, ok := f[field]; ok {
		return value
	}
	return UnavailableField()
}

// completeCapture 构造一条所有字段都可用的假 capture：
// status 是十进制字符串，header 是 "name: value" 行按观察顺序以 LF 连接。
func completeCapture() testFields {
	return testFields{
		FieldURL:        AvailableField("https://api.example.test/v1/orders?source=agent"),
		FieldDomain:     AvailableField("api.example.test"),
		FieldMethod:     AvailableField("POST"),
		FieldStatus:     AvailableField("201"),
		FieldReqHeaders: AvailableField("accept: application/json\nx-request-id: request-1"),
		FieldResHeaders: AvailableField("content-type: application/json"),
		FieldReqBody:    AvailableField(`{"request":true}`),
		FieldResBody:    AvailableField(`{"fallback":false}`),
	}
}

// mustEvaluate 编译并求值，任何错误都视为测试失败。
func mustEvaluate(t *testing.T, compiled *Filter, fields Fields) Evaluation {
	t.Helper()
	evaluation, err := compiled.Evaluate(context.Background(), fields)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	return evaluation
}

// evaluateSource 编译并求值一个表达式。
func evaluateSource(t *testing.T, source string, fields Fields) Evaluation {
	t.Helper()
	compiled, err := Compile(source, Options{})
	if err != nil {
		t.Fatalf("compile %q: %v", source, err)
	}
	return mustEvaluate(t, compiled, fields)
}

// TestEvaluateKleeneTruthTable 覆盖 3×3 真值表（spec §7.3 的固定表）。
func TestEvaluateKleeneTruthTable(t *testing.T) {
	// TRUE 用 method 命中，FALSE 用 method 未命中，UNKNOWN 用不可用的 res.body。
	terms := map[Truth]string{
		TruthTrue:    "m:post",
		TruthFalse:   "m:get",
		TruthUnknown: "resB:anything",
	}
	fields := completeCapture()
	delete(fields, FieldResBody)

	type expectation struct {
		and Truth
		or  Truth
	}
	table := map[[2]Truth]expectation{
		{TruthTrue, TruthTrue}:       {and: TruthTrue, or: TruthTrue},
		{TruthTrue, TruthFalse}:      {and: TruthFalse, or: TruthTrue},
		{TruthTrue, TruthUnknown}:    {and: TruthUnknown, or: TruthTrue},
		{TruthFalse, TruthTrue}:      {and: TruthFalse, or: TruthTrue},
		{TruthFalse, TruthFalse}:     {and: TruthFalse, or: TruthFalse},
		{TruthFalse, TruthUnknown}:   {and: TruthFalse, or: TruthUnknown},
		{TruthUnknown, TruthTrue}:    {and: TruthUnknown, or: TruthTrue},
		{TruthUnknown, TruthFalse}:   {and: TruthFalse, or: TruthUnknown},
		{TruthUnknown, TruthUnknown}: {and: TruthUnknown, or: TruthUnknown},
	}
	for inputs, want := range table {
		left, right := terms[inputs[0]], terms[inputs[1]]
		if got := evaluateSource(t, left+" && "+right, fields).Value; got != want.and {
			t.Fatalf("%v && %v = %v, want %v", inputs[0], inputs[1], got, want.and)
		}
		if got := evaluateSource(t, left+" || "+right, fields).Value; got != want.or {
			t.Fatalf("%v || %v = %v, want %v", inputs[0], inputs[1], got, want.or)
		}
	}
}

// TestEvaluateUnknownFieldsOrderAndDedup 校验 unknown 字段按固定顺序去重输出。
func TestEvaluateUnknownFieldsOrderAndDedup(t *testing.T) {
	fields := completeCapture()
	delete(fields, FieldResBody)
	delete(fields, FieldResHeaders)
	evaluation := evaluateSource(t, "resB:x || resB:y || resH:z", fields)
	if evaluation.Value != TruthUnknown {
		t.Fatalf("value = %v, want unknown", evaluation.Value)
	}
	want := []Field{FieldResHeaders, FieldResBody}
	if strings.Join(fieldNames(evaluation.UnknownFields), ",") != strings.Join(fieldNames(want), ",") {
		t.Fatalf("unknown fields = %v, want %v", evaluation.UnknownFields, want)
	}
}

// fieldNames 把字段列表转成字符串切片，便于比较。
func fieldNames(fields []Field) []string {
	names := make([]string, len(fields))
	for index, field := range fields {
		names[index] = string(field)
	}
	return names
}

// TestEvaluateFieldCandidates 校验各字段的取值形状与大小写折叠。
func TestEvaluateFieldCandidates(t *testing.T) {
	fields := completeCapture()
	cases := []struct {
		source string
		want   Truth
	}{
		{"m:post", TruthTrue},    // method 完全相等，大小写不敏感
		{"s:201", TruthTrue},     // status 是十进制字符串
		{"s:\"201\"", TruthTrue}, // 引号形式同样要求三位数字
		{"d:api.example.test", TruthTrue},
		{"source=agent", TruthTrue}, // 无前缀 pattern 匹配 url
		{"reqH:\"x-request-id: request-1\"", TruthTrue},
		{"resH:content-type", TruthTrue},
		{"resB:fallback", TruthTrue},
		{"b:request", TruthTrue},
		{"m:delete", TruthFalse},
		{"s:500", TruthFalse},
		{"resB:absent", TruthFalse},
	}
	for _, testCase := range cases {
		if got := evaluateSource(t, testCase.source, fields).Value; got != testCase.want {
			t.Fatalf("%q = %v, want %v", testCase.source, got, testCase.want)
		}
	}
}

// TestEvaluateRegexFlags 校验 i/m/s 映射到 Go 内联 flags，u 只接受不改变行为。
func TestEvaluateRegexFlags(t *testing.T) {
	fields := testFields{
		FieldMethod:  AvailableField("POST"),
		FieldResBody: AvailableField("line1\nline2\n"),
	}
	cases := []struct {
		source string
		want   Truth
	}{
		{"m:/^post$/", TruthFalse},
		{"m:/^post$/i", TruthTrue},
		{"resB:/LINE2/", TruthFalse},
		{"resB:/line1.line2/", TruthFalse}, // 没有 s，`.` 不跨行
		{"resB:/line1.line2/s", TruthTrue}, // s 让 `.` 跨行
		{"resB:/^line2$/", TruthFalse},     // 没有 m，`^` 只认字符串开头
		{"resB:/^line2$/m", TruthTrue},     // m 让 `^` 认行首
		{"m:/^post$/iu", TruthTrue},        // u 只接受，不改变行为
	}
	for _, testCase := range cases {
		if got := evaluateSource(t, testCase.source, fields).Value; got != testCase.want {
			t.Fatalf("%q = %v, want %v", testCase.source, got, testCase.want)
		}
	}
}

// TestEvaluateTruncatedAndUnavailable 校验三值语义在截断与不可用上的行为。
func TestEvaluateTruncatedAndUnavailable(t *testing.T) {
	truncated := completeCapture()
	truncated[FieldResBody] = TruncatedField(`{"visible":"prefix"}`)
	truncated[FieldResHeaders] = TruncatedField("x-prefix: present")

	if got := evaluateSource(t, "resB:visible", truncated).Value; got != TruthTrue {
		t.Fatalf("prefix hit = %v, want true", got)
	}
	evaluation := evaluateSource(t, "resB:missing", truncated)
	if evaluation.Value != TruthUnknown || len(evaluation.UnknownFields) != 1 || evaluation.UnknownFields[0] != FieldResBody {
		t.Fatalf("prefix miss = %+v, want unknown on res.body", evaluation)
	}
	if got := evaluateSource(t, "resH:missing", truncated).Value; got != TruthUnknown {
		t.Fatalf("truncated header miss = %v, want unknown", got)
	}

	absent := completeCapture()
	absent[FieldResBody] = UnavailableField()
	absent[FieldResHeaders] = UnavailableField()
	if got := evaluateSource(t, "resB:missing", absent).Value; got != TruthUnknown {
		t.Fatalf("absent body = %v, want unknown", got)
	}
	if got := evaluateSource(t, "resH:missing", absent).Value; got != TruthUnknown {
		t.Fatalf("unavailable header = %v, want unknown", got)
	}
}

// TestEvaluateZeroFieldValueIsUnavailable 校验 Fields 实现的零值落到「不可用」。
//
// 漏填字段必须变成 unknown，不能悄悄当成「可用但为空」：后者会让 search 直接漏掉请求。
func TestEvaluateZeroFieldValueIsUnavailable(t *testing.T) {
	fields := zeroFields{}
	if got := evaluateSource(t, "s:201", fields).Value; got != TruthUnknown {
		t.Fatalf("zero field value = %v, want unknown", got)
	}
}

// zeroFields 是故意什么都不填的 Fields 实现。
type zeroFields struct{}

// FieldValue 实现 Fields，返回零值。
func (zeroFields) FieldValue(Field) FieldValue { return FieldValue{} }

// TestEvaluateFieldBudgetTruncatesAtLimit 校验超长字段只匹配 3 MiB 前缀。
func TestEvaluateFieldBudgetTruncatesAtLimit(t *testing.T) {
	if FieldMatchLimitBytes != 3*1024*1024 {
		t.Fatalf("FieldMatchLimitBytes = %d, want 3 MiB", FieldMatchLimitBytes)
	}
	// 前缀里命中：可证明 true。
	body := strings.Repeat("a", FieldMatchLimitBytes) + "NEEDLE_AFTER_LIMIT"
	fields := completeCapture()
	fields[FieldReqBody] = AvailableField(body)
	if got := evaluateSource(t, "reqB:aaa", fields).Value; got != TruthTrue {
		t.Fatalf("prefix hit = %v, want true", got)
	}
	// 只在被截断的尾部出现：不能证明 false，只能 unknown。
	evaluation := evaluateSource(t, "reqB:needle_after_limit", fields)
	if evaluation.Value != TruthUnknown || len(evaluation.UnknownFields) != 1 ||
		evaluation.UnknownFields[0] != FieldReqBody {
		t.Fatalf("beyond limit = %+v, want unknown on req.body", evaluation)
	}
	// 完整内容里确实没有：可以证明 false。
	exact := append([]byte(nil), body[:FieldMatchLimitBytes]...)
	fields[FieldReqBody] = AvailableField(string(exact))
	if got := evaluateSource(t, "reqB:needle_after_limit", fields).Value; got != TruthFalse {
		t.Fatalf("complete miss = %v, want false", got)
	}
	// 正则也走同一个预算。
	if got := evaluateSource(t, "reqB:/z{3}/", fields).Value; got != TruthFalse {
		t.Fatalf("regex complete miss = %v, want false", got)
	}
}

// TestEvaluateShortCircuitSkipsFields 校验短路后不再读取后续字段。
//
// 这既是性能边界也是语义边界：method 已证伪时不应该读 3 MiB 响应体，
// 也不应该把没求值的字段记进 unknown 诊断。
func TestEvaluateShortCircuitSkipsFields(t *testing.T) {
	counting := &countingFields{base: completeCapture()}
	compiled, err := Compile("m:get && reqB:request", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if evaluation := mustEvaluate(t, compiled, counting); evaluation.Value != TruthFalse {
		t.Fatalf("value = %v, want false", evaluation.Value)
	}
	if counting.read[FieldReqBody] != 0 {
		t.Fatalf("req.body reads = %d, want 0", counting.read[FieldReqBody])
	}
}

// countingFields 记录每个字段被读取的次数。
type countingFields struct {
	base testFields
	read map[Field]int
}

// FieldValue 实现 Fields。
func (f *countingFields) FieldValue(field Field) FieldValue {
	if f.read == nil {
		f.read = make(map[Field]int)
	}
	f.read[field]++
	return f.base.FieldValue(field)
}

// TestEvaluateContextTimeout 校验截止超时返回 FILTER_EVALUATION_TIMEOUT。
func TestEvaluateContextTimeout(t *testing.T) {
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	// 已经过期的截止时间：确定性失败，不需要 sleep。
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = compiled.Evaluate(ctx, completeCapture())
	stable := requireCode(t, err, CodeEvaluationTimeout)
	if stable.Category != protocol.CategoryOperational || stable.Category.ExitCode() != protocol.ExitFailure {
		t.Fatalf("category/exit = %q/%d, want operational/1", stable.Category, stable.Category.ExitCode())
	}
}

// TestEvaluateContextCancelled 校验取消返回 CLI_COMMAND_CANCELLED。
func TestEvaluateContextCancelled(t *testing.T) {
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = compiled.Evaluate(ctx, completeCapture())
	stable := requireCode(t, err, protocol.CodeCancelled)
	if stable.Category != protocol.CategoryOperational {
		t.Fatalf("category = %q, want operational", stable.Category)
	}
}

// TestEvaluateChecksDeadlineBetweenFields 校验截止检查发生在字段之间。
//
// 第一个谓词读字段时取消 context，第二个谓词必须在开始匹配前发现并报错，
// 证明「最多超出一个字段的求值时间」这个边界是真实的。
func TestEvaluateChecksDeadlineBetweenFields(t *testing.T) {
	compiled, err := Compile("m:post && s:201", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fields := &cancellingFields{base: completeCapture(), cancel: cancel, field: FieldMethod}
	_, err = compiled.Evaluate(ctx, fields)
	requireCode(t, err, protocol.CodeCancelled)
}

// cancellingFields 在读取指定字段时取消 context。
type cancellingFields struct {
	base   testFields
	cancel context.CancelFunc
	field  Field
}

// FieldValue 实现 Fields。
func (f *cancellingFields) FieldValue(field Field) FieldValue {
	if field == f.field {
		f.cancel()
	}
	return f.base.FieldValue(field)
}

// TestEvaluateNilContext 校验 nil context 被当作没有截止，而不是 panic。
func TestEvaluateNilContext(t *testing.T) {
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	//nolint:staticcheck // 显式覆盖 nil context 的防御分支。
	evaluation, err := compiled.Evaluate(nil, completeCapture())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if evaluation.Value != TruthTrue {
		t.Fatalf("value = %v, want true", evaluation.Value)
	}
}

// TestEvaluateNilFields 校验漏接 Fields 时返回稳定 internal 错误而不是 panic。
func TestEvaluateNilFields(t *testing.T) {
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	_, err = compiled.Evaluate(context.Background(), nil)
	requireCode(t, err, protocol.CodeInternal)
}

// TestEvaluateConcurrentUse 校验同一 Filter 可以并发求值。
func TestEvaluateConcurrentUse(t *testing.T) {
	compiled, err := Compile("m:/^post$/i && resB:fallback", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	fields := completeCapture()
	done := make(chan Truth, 8)
	for range 8 {
		go func() {
			evaluation, err := compiled.Evaluate(context.Background(), fields)
			if err != nil {
				done <- Truth("error")
				return
			}
			done <- evaluation.Value
		}()
	}
	for range 8 {
		if value := <-done; value != TruthTrue {
			t.Fatalf("concurrent value = %v, want true", value)
		}
	}
}

// TestAggregateDiagnostics 校验 unknown 诊断按 distinct trafficId 聚合。
func TestAggregateDiagnostics(t *testing.T) {
	unknownResBody := Evaluation{Value: TruthUnknown, UnknownFields: []Field{FieldResBody}}
	unknownBoth := Evaluation{Value: TruthUnknown, UnknownFields: []Field{FieldResHeaders, FieldResBody}}
	determinedFalse := Evaluation{Value: TruthFalse, UnknownFields: []Field{}}

	diagnostics := AggregateDiagnostics([]DiagnosticInput{
		{TrafficID: "same", Evaluation: unknownResBody},
		{TrafficID: "same", Evaluation: unknownBoth},
		{TrafficID: "other", Evaluation: unknownBoth},
		{TrafficID: "determined", Evaluation: determinedFalse},
	})
	if diagnostics.UnknownCount != 2 {
		t.Fatalf("unknownCount = %d, want 2", diagnostics.UnknownCount)
	}
	if diagnostics.UnknownByField[FieldResBody] != 2 || diagnostics.UnknownByField[FieldResHeaders] != 2 {
		t.Fatalf("unknownByField = %v", diagnostics.UnknownByField)
	}
	if _, ok := diagnostics.UnknownByField[FieldMethod]; ok {
		t.Fatalf("unknownByField must not contain unrelated fields: %v", diagnostics.UnknownByField)
	}

	empty := AggregateDiagnostics(nil)
	if empty.UnknownCount != 0 || empty.UnknownByField == nil || len(empty.UnknownByField) != 0 {
		t.Fatalf("empty diagnostics = %+v, want zero counts and non-nil map", empty)
	}
}

// TestEvaluationAndDiagnosticsJSONShape 校验 wait/search summary 依赖的 JSON 形状。
//
// Field 是字符串类型，作为 unknownByField 的键必须原样输出字段名；空诊断输出 {} 而不是 null。
func TestEvaluationAndDiagnosticsJSONShape(t *testing.T) {
	unknownEvaluation := Evaluation{Value: TruthUnknown, UnknownFields: []Field{FieldResBody}}
	encoded, err := protocol.MarshalValue(unknownEvaluation)
	if err != nil {
		t.Fatalf("marshal evaluation: %v", err)
	}
	if got := string(encoded); got != `{"value":"unknown","unknownFields":["res.body"]}` {
		t.Fatalf("evaluation JSON = %s", got)
	}

	determinedEvaluation := determined(TruthTrue)
	encoded, err = protocol.MarshalValue(determinedEvaluation)
	if err != nil {
		t.Fatalf("marshal determined: %v", err)
	}
	if got := string(encoded); got != `{"value":"true","unknownFields":[]}` {
		t.Fatalf("determined JSON = %s", got)
	}

	encoded, err = protocol.MarshalValue(AggregateDiagnostics([]DiagnosticInput{
		{TrafficID: "a", Evaluation: unknownEvaluation},
		{TrafficID: "b", Evaluation: unknownEvaluation},
	}))
	if err != nil {
		t.Fatalf("marshal diagnostics: %v", err)
	}
	if got := string(encoded); got != `{"unknownCount":2,"unknownByField":{"res.body":2}}` {
		t.Fatalf("diagnostics JSON = %s", got)
	}
	encoded, err = protocol.MarshalValue(AggregateDiagnostics(nil))
	if err != nil {
		t.Fatalf("marshal empty diagnostics: %v", err)
	}
	if got := string(encoded); got != `{"unknownCount":0,"unknownByField":{}}` {
		t.Fatalf("empty diagnostics JSON = %s", got)
	}
}

// TestAllFieldsOrder 校验诊断字段集合的固定顺序。
func TestAllFieldsOrder(t *testing.T) {
	want := "url,domain,method,status,req.headers,res.headers,req.body,res.body"
	if got := strings.Join(fieldNames(AllFields), ","); got != want {
		t.Fatalf("AllFields = %s, want %s", got, want)
	}
}
