package filter

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestRegexUnsupportedConstructs 覆盖预扫必须识别的「JS 合法而 Go 不支持」构造。
//
// 判定不能依赖 Go 的报错文字：Go 把 (?<=a)b 报成 invalid named capture，把 (a)\1 报成
// invalid escape sequence，两者都无法和真正的拼写错误区分（ADR 0018）。
func TestRegexUnsupportedConstructs(t *testing.T) {
	cases := []struct {
		source    string
		construct string
	}{
		{"m:/(?=post)/", ConstructLookahead},
		{"m:/(?!post)/", ConstructLookahead},
		{"m:/(?<=pre)post/", ConstructLookbehind},
		{"m:/(?<!pre)post/", ConstructLookbehind},
		{"m:/(a)\\1/", ConstructBackreference},
		{"m:/\\k<name>/", ConstructBackreference},
		{"m:/(?>post)/", ConstructAtomicGroup},
		{"m:/\\u0041/", ConstructUnicodeEscape},
		{"m:/\\u{41}/", ConstructUnicodeEscape},
		{"m:/\\cA/", ConstructControlEscape},
		{"m:/end\\Z/", ConstructEndTextEscape},
		{"m:/\\e/", ConstructEscapeE},
		// ES 的 u 模式允许 `\p{Script=...}` / `\p{Script_Extensions=...}`，Go 只认 `\p{Greek}`
		// 这类不带 `=` 的属性名。
		{"m:/\\p{Script=Greek}/", "unicode-property"},
		{"m:/\\P{Script=Latin}/", "unicode-property"},
		// \8/\9 在 JS Annex B 是 identity escape（字面量 8/9），Go 一律拒绝；\k 后不是 < 同理。
		{"m:/\\8/", "identity-escape"},
		{"m:/\\9/", "identity-escape"},
		{"m:/\\80/", "identity-escape"},
		{"m:/\\90/", "identity-escape"},
		{"m:/\\kx/", "identity-escape"},
		{"m:/[\\8]/", "identity-escape"},
		{"m:/[^]/", ConstructNegatedEmptyClass},
		{"m:/[^]x/", ConstructNegatedEmptyClass},
		{"m:/a{1001}/", ConstructRepeatLimit},
		{"m:/a{2,1001}/", ConstructRepeatLimit},
		{"m:/a{1001,}/", ConstructRepeatLimit},
		{"m:/(a{1000}){1000}/", ConstructRepeatLimit},
		{"m:/(a{100}){20}/", ConstructRepeatLimit},
		// 字段默认是 url，预扫与字段无关。
		{"resB:/(?=x)/", ConstructLookahead},
	}
	for _, testCase := range cases {
		_, err := Compile(testCase.source, Options{})
		stable := requireCode(t, err, CodeRegexUnsupported)
		if stable.Details["construct"] != testCase.construct {
			t.Fatalf("%q construct = %#v, want %q", testCase.source, stable.Details["construct"], testCase.construct)
		}
	}
	// 重复次数上限错误要附上 Go 的上限值，Agent 才知道该改成多少。
	_, err := Compile("m:/a{1001}/", Options{})
	stable := requireCode(t, err, CodeRegexUnsupported)
	if stable.Details["maximum"] != MaxRepeatCount {
		t.Fatalf("maximum = %#v, want %d", stable.Details["maximum"], MaxRepeatCount)
	}
}

// TestRegexSyntaxInvalidBoundary 覆盖「不是 Go 不支持，而是真的写错了」的分界。
func TestRegexSyntaxInvalidBoundary(t *testing.T) {
	cases := []string{
		"m:/a{5,2}/",     // 数字倒序，JS 同样是语法错误
		"m:/a{1001,5}/",  // 数字倒序优先于超限
		"m:/(a/",         // 括号未闭合
		"m:/(a/",         // 括号未闭合（字符类未闭合的 /[a/ 不会被当成正则字面量）
		"m:/a**/",        // 重复运算符叠加
		"m:/\\p{Bogus}/", // 未定义的 Unicode 类
		"m:/a{1000}{2}/", // 重复运算符叠加
	}
	for _, source := range cases {
		_, err := Compile(source, Options{})
		requireCode(t, err, CodeSyntaxInvalid)
	}
	// 重复次数超过 Go 上限但乘机超过 1000 的表达式归 unsupported，而不是语法错误。
	if _, err := Compile("m:/(a{10}){10}/", Options{}); err != nil {
		t.Fatalf("100 次嵌套重复必须可编译: %v", err)
	}
}

// TestRegexAcceptsGoNativeSyntax 覆盖按 Go 原生语法接受的写法。
//
// 这些写法在 JS 里含义不同或不存在，但既然引擎是 Go，就按 Go 接受并在文档里说明差异。
func TestRegexAcceptsGoNativeSyntax(t *testing.T) {
	cases := []string{
		"m:/(?i)post/",
		"m:/\\Apost/",
		"m:/post\\z/",
		"m:/(?P<word>post)/",
		"m:/\\x{41}/",
		"m:/[[:alpha:]]+/",
		"m:/\\p{L}+/",
		"m:/\\p{Greek}+/",  // Go 直接支持脚本名，不带 `=` 时照旧通过
		"m:/[^]]/",         // Go 把紧跟 `[^` 的 `]` 当类内字面量
		"m:/[]a]/",         // Go 把它当包含 ] 和 a 的类
		"m:/\\12/",         // Go 的两位八进制转义
		"m:/\\123/",        // Go 的三位八进制转义
		"m:/\\Q{1001}\\E/", // Go 的字面量引用，不会被误认成重复次数
		"m:/\\(?=/",        // 转义的括号不是 lookahead
		"m:/[(?=]/",        // 字符类里的括号不是 lookahead
		"m:/a{1000}/",      // 恰好等于 Go 的重复上限
		"m:/a{1000,}/",     // 无上界但下限恰好等于上限：Go 允许
		"m:/(a{10}){10}/",  // 乘积恰好等于上限
	}
	for _, source := range cases {
		if _, err := Compile(source, Options{}); err != nil {
			t.Fatalf("%q must compile: %v", source, err)
		}
	}
}

// TestRegexInstructionLimit 校验编译后指令数上限。
func TestRegexInstructionLimit(t *testing.T) {
	// 默认上限：(?:ab){1000} 展开后是 2002 条指令。
	if _, err := Compile("m:/(?:ab){1000}/", Options{}); err != nil {
		requireLimit(t, err, LimitRegexInst, MaxRegexInstructions)
	} else {
		t.Fatal("(?:ab){1000} must exceed the default instruction limit")
	}
	// 收紧上限时，正常表达式也会被判超限：证明计数走的是编译后的程序。
	_, err := Compile("m:/abc/", Options{MaxInstructions: 2})
	requireLimit(t, err, LimitRegexInst, 2)
	// 恰好等于上限时通过。
	compiled, err := Compile("m:/abc/", Options{MaxInstructions: 5})
	if err != nil {
		t.Fatalf("exact instruction limit must pass: %v", err)
	}
	if !compiled.ContainsRegex() {
		t.Fatal("regex filter must report containsRegex")
	}
}

// TestRegexFlagsValidation 校验 flags 只允许 i/m/s/u、不允许重复。
func TestRegexFlagsValidation(t *testing.T) {
	for _, source := range []string{"m:/post/ii", "m:/post/g", "m:/post/y", "m:/post/x", "m:/post/d", "m:/post/v"} {
		_, err := Compile(source, Options{})
		requireCode(t, err, CodeSyntaxInvalid)
	}
	for _, source := range []string{"m:/post/", "m:/post/i", "m:/post/ms", "m:/post/imsu"} {
		if _, err := Compile(source, Options{}); err != nil {
			t.Fatalf("%q must compile: %v", source, err)
		}
	}
}

// TestGoRegexSourceFlags 校验 flags 到 Go 内联 flags 的映射。
func TestGoRegexSourceFlags(t *testing.T) {
	cases := []struct{ source, flags, want string }{
		{"post", "", "post"},
		{"post", "i", "(?i)post"},
		{"post", "m", "(?m)post"},
		{"post", "s", "(?s)post"},
		{"post", "u", "post"},
		{"post", "smi", "(?ims)post"},
		{"post", "imsu", "(?ims)post"},
	}
	for _, testCase := range cases {
		if got := goRegexSource(testCase.source, testCase.flags); got != testCase.want {
			t.Fatalf("goRegexSource(%q, %q) = %q, want %q", testCase.source, testCase.flags, got, testCase.want)
		}
	}
}

// recordingObserver 记录正则编译事件。
type recordingObserver struct{ events []RegexCompileEvent }

// ObserveRegexCompile 实现 RegexObserver。
func (o *recordingObserver) ObserveRegexCompile(event RegexCompileEvent) {
	o.events = append(o.events, event)
}

// TestRegexObserverRecordsEveryAttempt 校验观察点同时记录成功与失败的尝试。
//
// 检查点 5 的统计需要成功分母；只记失败样本无法说明「不支持需求有多频繁」（ADR 0014）。
func TestRegexObserverRecordsEveryAttempt(t *testing.T) {
	observer := &recordingObserver{}
	if _, err := Compile("m:/post/i || s:201 || resB:/(?=x)/ || b:/(a/", Options{Observer: observer}); err == nil {
		t.Fatal("expression must fail on the lookahead predicate")
	}
	want := []struct {
		outcome   RegexOutcome
		construct string
	}{
		{RegexOutcomeCompiled, ""},
		{RegexOutcomeUnsupported, ConstructLookahead},
	}
	if len(observer.events) != len(want) {
		t.Fatalf("events = %+v, want %d", observer.events, len(want))
	}
	for index, expected := range want {
		event := observer.events[index]
		if event.Outcome != expected.outcome || event.Construct != expected.construct {
			t.Fatalf("event %d = %+v, want outcome %q construct %q", index, event, expected.outcome, expected.construct)
		}
	}
	if observer.events[0].Field != FieldMethod || observer.events[0].Flags != "i" {
		t.Fatalf("first event = %+v, want method with i flag", observer.events[0])
	}

	limitObserver := &recordingObserver{}
	_, err := Compile("m:/abc/", Options{Observer: limitObserver, MaxInstructions: 2})
	requireCode(t, err, CodeLimitExceeded)
	if len(limitObserver.events) != 1 || limitObserver.events[0].Outcome != RegexOutcomeLimitExceeded {
		t.Fatalf("limit events = %+v", limitObserver.events)
	}

	syntaxObserver := &recordingObserver{}
	_, err = Compile("m:/(a/", Options{Observer: syntaxObserver})
	requireCode(t, err, CodeSyntaxInvalid)
	if len(syntaxObserver.events) != 1 || syntaxObserver.events[0].Outcome != RegexOutcomeSyntaxInvalid {
		t.Fatalf("syntax events = %+v", syntaxObserver.events)
	}
}

// noopObserver 记录是否被调用，用于确认 nil 观察点不会 panic、非 nil 观察点确实被调用。
type noopObserver struct{ calls int }

// ObserveRegexCompile 实现 RegexObserver。
func (o *noopObserver) ObserveRegexCompile(RegexCompileEvent) { o.calls++ }

// TestCompileZeroOptionsIsProductionReady 用真实构造函数（不注入任何依赖）验证生产装配。
//
// 零值 Options 是命令层的实际用法：观察点为 nil、上限取默认值。这里断言 nil 观察点不会
// 让编译 panic，并走到求值的真实匹配路径，避免「默认值只补在内部副本上」这类装配漏配。
func TestCompileZeroOptionsIsProductionReady(t *testing.T) {
	compiled, err := Compile("d:api.example.test && m:/^post$/i && (s:201 || resB:/fallback/)", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !compiled.ContainsRegex() {
		t.Fatal("containsRegex must be true")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	evaluation, err := compiled.Evaluate(ctx, completeCapture())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if evaluation.Value != TruthTrue {
		t.Fatalf("value = %v, want true", evaluation.Value)
	}
	// 非 nil 观察点同样走真实路径。
	observer := &noopObserver{}
	if _, err := Compile("m:/post/ && resB:/fallback/", Options{Observer: observer}); err != nil {
		t.Fatalf("compile with observer: %v", err)
	}
	if observer.calls != 2 {
		t.Fatalf("observer calls = %d, want 2", observer.calls)
	}
}

// TestCompileSubstringIsNotLoweredTwice 校验子串针只在编译期折叠，且空针匹配一切。
func TestCompileSubstringIsNotLoweredTwice(t *testing.T) {
	compiled, err := Compile(`reqB:"ReQuEsT"`, Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if got := compiled.Root().Predicate.Pattern.Substring; got != "ReQuEsT" {
		t.Fatalf("AST 保留原文 = %q", got)
	}
	if got := compiled.matchers[0].needle; got != "request" {
		t.Fatalf("matcher needle = %q, want request", got)
	}
	empty, err := Compile(`reqB:""`, Options{})
	if err != nil {
		t.Fatalf("compile empty: %v", err)
	}
	if got := mustEvaluate(t, empty, completeCapture()).Value; got != TruthTrue {
		t.Fatalf("empty needle = %v, want true", got)
	}
}

// TestScanUnsupportedAvoidsFalsePositives 覆盖预扫不能误判的写法。
func TestScanUnsupportedAvoidsFalsePositives(t *testing.T) {
	cases := []string{
		`\(?=`,      // 转义括号
		`[(?=]`,     // 字符类里的括号
		`[\]]`,      // 字符类里的转义右括号
		`a\{1001\}`, // 转义花括号是字面量
		`[a{1001}]`, // 字符类里的花括号
		`\x{41}`,    // Go 的码点转义，不是重复次数
		`\p{L}{2}`,  // Unicode 类 + 正常重复
		`a{1000}`,   // 恰好等于 Go 的重复上限
	}
	for _, source := range cases {
		if construct, ok := scanUnsupportedRegex(source); ok {
			t.Fatalf("%q 误判成 %q", source, construct)
		}
	}
	if construct, ok := scanUnsupportedRegex(strings.Repeat("a", 8)); ok {
		t.Fatalf("plain literal 误判成 %q", construct)
	}
}
