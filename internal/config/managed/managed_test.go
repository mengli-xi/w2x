package managed

import (
	"strings"
	"testing"

	"w2x/internal/config"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/whistle/control"
)

const testUpdatedAt = "2026-07-17T00:00:00.000Z"

// TestRenderRecordBodyOrdersRulesThenValuesAndSelectsFence 校验组合渲染与 fence 选择。
func TestRenderRecordBodyOrdersRulesThenValuesAndSelectsFence(t *testing.T) {
	ruleSet := mustRules(t, []rules.Rule{
		{Name: "rule", Value: "/api resMerge://{w2x:record:login:patch.json}"},
	})
	valueSet := mustValues(t, []values.Source{
		{Name: "z", Value: "tail", UpdatedAt: testUpdatedAt},
		{Name: "patch.json", Value: "before ``` after\n", UpdatedAt: testUpdatedAt},
	})

	body, err := RenderRecordBody(ruleSet, valueSet, "login")
	if err != nil {
		t.Fatalf("RenderRecordBody(): %v", err)
	}
	want := "# @w2x:rule name=rule\n" +
		"/api resMerge://{w2x:record:login:patch.json}\n" +
		"# @w2x:end name=rule\n" +
		"\n" +
		"# @w2x:value name=patch.json\n" +
		"```` w2x:record:login:patch.json\n" +
		"before ``` after\n" +
		"\n" +
		"````\n" +
		"# @w2x:end-value name=patch.json\n" +
		"\n" +
		"# @w2x:value name=z\n" +
		"``` w2x:record:login:z\n" +
		"tail\n" +
		"```\n" +
		"# @w2x:end-value name=z\n"
	if body != want {
		t.Fatalf("record body:\n%q\nwant:\n%q", body, want)
	}
	if strings.HasPrefix(body, control.HTTPSInterceptBaseline) {
		t.Fatal("record body must not carry the Session HTTPS baseline")
	}
}

// TestRenderSessionBodyUsesSharedBaselineAndSupportsEmptyValue 校验共享 Session 基线与空值支持。
func TestRenderSessionBodyUsesSharedBaselineAndSupportsEmptyValue(t *testing.T) {
	valueSet := mustValues(t, []values.Source{{Name: "empty", Value: "", UpdatedAt: testUpdatedAt}})
	body, err := RenderSessionBody(mustRules(t, nil), valueSet)
	if err != nil {
		t.Fatalf("RenderSessionBody(): %v", err)
	}
	want := "* enable://intercept\n\n# @w2x:value name=empty\n``` w2x:session:empty\n\n```\n# @w2x:end-value name=empty\n"
	if body != want {
		t.Fatalf("session body:\n%q\nwant:\n%q", body, want)
	}

	empty, err := RenderSessionBody(mustRules(t, nil), mustValues(t, nil))
	if err != nil {
		t.Fatalf("empty session: %v", err)
	}
	if empty != control.HTTPSInterceptBaseline {
		t.Fatalf("empty session body = %q, want shared baseline %q", empty, control.HTTPSInterceptBaseline)
	}
}

// TestRenderRulesUsesFixedMarkersBlankSeparationAndFinalNewline 校验多行 block 的 marker、空行与末尾换行。
func TestRenderRulesUsesFixedMarkersBlankSeparationAndFinalNewline(t *testing.T) {
	body, err := RenderRecordBody(mustRules(t, []rules.Rule{
		{Name: "z-last", Value: "z one\nz two"},
		{Name: "a-first", Value: "\nleading and trailing\n"},
	}), mustValues(t, nil), "perf-c")
	if err != nil {
		t.Fatalf("RenderRecordBody(): %v", err)
	}
	want := "# @w2x:rule name=a-first\n\nleading and trailing\n\n# @w2x:end name=a-first\n\n" +
		"# @w2x:rule name=z-last\nz one\nz two\n# @w2x:end name=z-last\n"
	if body != want {
		t.Fatalf("body:\n%q\nwant:\n%q", body, want)
	}
}

// TestRelativeValueReferences 校验相对值引用的展开边界。
func TestRelativeValueReferences(t *testing.T) {
	session := func(value string) string { return renderSessionRule(t, value) }
	record := func(value string) string { return renderRecordRule(t, value, "perf-c") }

	t.Run("expands a bare name against the rendering scope", func(t *testing.T) {
		if got := session("/api resMerge://{engine.json}"); got != "/api resMerge://{w2x:session:engine.json}" {
			t.Fatalf("session = %q", got)
		}
		if got := record("/api resMerge://{engine.json}"); got != "/api resMerge://{w2x:record:perf-c:engine.json}" {
			t.Fatalf("record = %q", got)
		}
	})

	t.Run("expands every operator position in one multi-line value", func(t *testing.T) {
		if got := record("/api resMerge://{engine.json}\n/cfg resBody://{config}  resHeaders://{headers.json}"); got !=
			"/api resMerge://{w2x:record:perf-c:engine.json}\n/cfg resBody://{w2x:record:perf-c:config}  resHeaders://{w2x:record:perf-c:headers.json}" {
			t.Fatalf("record = %q", got)
		}
	})

	t.Run("expands a bare shorthand token", func(t *testing.T) {
		if got := record("/cfg resBody://{config}  {engine.json}"); got !=
			"/cfg resBody://{w2x:record:perf-c:config}  {w2x:record:perf-c:engine.json}" {
			t.Fatalf("record = %q", got)
		}
		if got := session("/api {engine.json}"); got != "/api {w2x:session:engine.json}" {
			t.Fatalf("session = %q", got)
		}
	})

	t.Run("expands whichever token carries the operator", func(t *testing.T) {
		if got := session("resMerge://{engine.json} /api"); got != "resMerge://{w2x:session:engine.json} /api" {
			t.Fatalf("session = %q", got)
		}
		if got := session("resBody://{a.json} resHeaders://{b.json} /api /cfg"); got !=
			"resBody://{w2x:session:a.json} resHeaders://{w2x:session:b.json} /api /cfg" {
			t.Fatalf("session = %q", got)
		}
	})

	t.Run("expands even when the Value does not exist", func(t *testing.T) {
		if got := session("/api resMerge://{absent.json}"); got != "/api resMerge://{w2x:session:absent.json}" {
			t.Fatalf("session = %q", got)
		}
	})

	t.Run("treats a standalone brace token as a key exactly like Whistle", func(t *testing.T) {
		// Whistle 的 formatShorthand 会把 `{8}` 补成 `file://{8}` 当值引用，所以这里跟着展开。
		// 量词永远黏在被量化的原子上，不会自成一个 token，因此这一支碰不到真正的量词。
		if got := session("/api {8}"); got != "/api {w2x:session:8}" {
			t.Fatalf("session = %q", got)
		}
		// `{2,5}` 的逗号不在值名文法里，第二层判据把它挡住。
		if got := session("/api {2,5}"); got != "/api {2,5}" {
			t.Fatalf("session = %q", got)
		}
	})

	t.Run("leaves regex quantifiers in the pattern token untouched", func(t *testing.T) {
		// 生产事故：无位置的全文扫描把 `{8}` 改写成 `{w2x:session:8}`，正则语义全变、规则静默失配。
		value := `/^https:\/\/a\.com\/\w{8}$/ file:///tmp/x`
		if got := session(value); got != value {
			t.Fatalf("session = %q", got)
		}
	})

	patternCases := []string{
		`/^\d{3}$/ statusCode://200`,
		`/^\d{2,5}$/ statusCode://200`,
		`/^\d{3,}$/ statusCode://200`,
		`/^\d{0,}$/ statusCode://200`,
		`/^[a-z]{8}$/ statusCode://200`,
		`statusCode://200 /^\w{8}$/`,
		`/api excludeFilter:///\d{4}/ statusCode://200`,
	}
	for _, value := range patternCases {
		if got := session(value); got != value {
			t.Fatalf("session pattern %q = %q", value, got)
		}
		if got := record(value); got != value {
			t.Fatalf("record pattern %q = %q", value, got)
		}
	}

	passThrough := []string{
		"/api resMerge://{w2x:session:engine.json}",
		"/api resMerge://{w2x:record:perf-c:engine.json}",
		"/api resMerge://{w2x:record:perf-a:engine.json}",
		"/api reqScript://{/Users/tester/project/scripts/request.js}",
		`/api resHeaders://{"x-ct-case-rule":"abc"}`,
		"/api resMerge://{}",
		"/api resMerge://{engine.json",
		"/api resMerge://engine.json}",
		"/api resMerge://{{engine.json}}",
		"/api resMerge://{outer{engine.json}tail}",
		"/api resHeaders://{w2x.identity}",
		"/api resMerge://{Engine.json}",
		"/api resBody://prefix{engine.json}",
		"/api tail{engine.json}",
		`http://a.com/\w{8} statusCode://200`,
		"http://a.com/{engine.json} statusCode://200",
		"# resMerge://{engine.json} 只是注释",
	}
	for _, value := range passThrough {
		if got := session(value); got != value {
			t.Fatalf("session pass-through %q = %q", value, got)
		}
		if got := record(value); got != value {
			t.Fatalf("record pass-through %q = %q", value, got)
		}
	}

	t.Run("still expands a brace group glued to a pattern token own ://", func(t *testing.T) {
		// 已知近似，按当前行为钉住：模式 token 自带 `://` 且紧跟 `{` 时会落进算子分支。
		// Whistle 的 isPattern 判它是模式、getKey 不作用于它，这里多展开一次；可观察行为不变，
		// 因为 host 位置带 `{` 的规则改写前后都永远匹配不上。不要当 bug 顺手改成原样输出。
		if got := session("http://{engine.json}/x statusCode://200"); got !=
			"http://{w2x:session:engine.json}/x statusCode://200" {
			t.Fatalf("session = %q", got)
		}
		if got := record("http://{engine.json}/x statusCode://200"); got !=
			"http://{w2x:record:perf-c:engine.json}/x statusCode://200" {
			t.Fatalf("record = %q", got)
		}
	})

	t.Run("expands only the operator token on a mixed line", func(t *testing.T) {
		value := `/^https:\/\/a\.com\/\w{8}$/ resMerge://{engine.json} reqScript://{/Users/x/req.js}`
		want := `/^https:\/\/a\.com\/\w{8}$/ resMerge://{w2x:record:perf-c:engine.json} reqScript://{/Users/x/req.js}`
		if got := record(value); got != want {
			t.Fatalf("record = %q", got)
		}
	})

	t.Run("never expands inside a comment tail", func(t *testing.T) {
		if got := session("/api resMerge://{engine.json} # 备用 resMerge://{other.json}"); got !=
			"/api resMerge://{w2x:session:engine.json} # 备用 resMerge://{other.json}" {
			t.Fatalf("session = %q", got)
		}
	})

	t.Run("preserves tabs, runs of spaces and trailing whitespace byte for byte", func(t *testing.T) {
		if got := session("/api\t\tresMerge://{engine.json}   resBody://{b.json}  \t"); got !=
			"/api\t\tresMerge://{w2x:session:engine.json}   resBody://{w2x:session:b.json}  \t" {
			t.Fatalf("session = %q", got)
		}
		if got := session("  \t/api  resMerge://{engine.json}"); got !=
			"  \t/api  resMerge://{w2x:session:engine.json}" {
			t.Fatalf("session = %q", got)
		}
	})

	t.Run("keeps a multi-line value with comments and quantifiers intact line by line", func(t *testing.T) {
		value := strings.Join([]string{
			"# 拦截短 id",
			`/^https:\/\/a\.com\/\w{8}$/ resMerge://{engine.json}`,
			"",
			"/^\\d{2,5}$/\tstatusCode://200 # 尾注释 {engine.json}",
		}, "\n")
		want := strings.Join([]string{
			"# 拦截短 id",
			`/^https:\/\/a\.com\/\w{8}$/ resMerge://{w2x:session:engine.json}`,
			"",
			"/^\\d{2,5}$/\tstatusCode://200 # 尾注释 {engine.json}",
		}, "\n")
		if got := session(value); got != want {
			t.Fatalf("session = %q", got)
		}
	})

	t.Run("keeps canonical rules untouched and stays a pure function", func(t *testing.T) {
		ruleSet := mustRules(t, []rules.Rule{{Name: "rule", Value: "/api resMerge://{engine.json}"}})
		valueSet := mustValues(t, []values.Source{{Name: "engine.json", Value: "{}", UpdatedAt: testUpdatedAt}})
		if ruleSet.Rules[0].Value != "/api resMerge://{engine.json}" {
			t.Fatalf("canonical rule = %q", ruleSet.Rules[0].Value)
		}
		first, err := RenderRecordBody(ruleSet, valueSet, "perf-c")
		if err != nil {
			t.Fatalf("RenderRecordBody(): %v", err)
		}
		second, err := RenderRecordBody(ruleSet, valueSet, "perf-c")
		if err != nil || first != second {
			t.Fatalf("render is not pure: %v", err)
		}
		other, err := RenderRecordBody(ruleSet, valueSet, "perf-a")
		if err != nil {
			t.Fatalf("RenderRecordBody(perf-a): %v", err)
		}
		if other == first {
			t.Fatal("different record scopes rendered identical bodies")
		}
	})
}

// TestGoldenBodies 覆盖规格中点名的 golden 形状。
func TestGoldenBodies(t *testing.T) {
	ruleSet := mustRules(t, []rules.Rule{{
		Name: "golden",
		Value: `/^https:\/\/a\.com\/\w{8}$/ resMerge://{engine.json} ` +
			`reqScript://{/Users/me/req.js} resHeaders://{"x-ct-case-rule":"abc"}`,
	}})
	valueSet := mustValues(t, []values.Source{
		{Name: "engine.json", Value: "{\"enable\":true}", UpdatedAt: testUpdatedAt},
	})
	body, err := RenderSessionBody(ruleSet, valueSet)
	if err != nil {
		t.Fatalf("RenderSessionBody(): %v", err)
	}
	want := "* enable://intercept\n\n" +
		"# @w2x:rule name=golden\n" +
		`/^https:\/\/a\.com\/\w{8}$/ resMerge://{w2x:session:engine.json} ` +
		`reqScript://{/Users/me/req.js} resHeaders://{"x-ct-case-rule":"abc"}` + "\n" +
		"# @w2x:end name=golden\n" +
		"\n" +
		"# @w2x:value name=engine.json\n" +
		"``` w2x:session:engine.json\n" +
		"{\"enable\":true}\n" +
		"```\n" +
		"# @w2x:end-value name=engine.json\n"
	if body != want {
		t.Fatalf("golden body:\n%q\nwant:\n%q", body, want)
	}
}

// TestSameValueNameIsIsolatedPerScope 固定 Session 与 Record 的同名 Value 互不影响。
func TestSameValueNameIsIsolatedPerScope(t *testing.T) {
	ruleSet := mustRules(t, []rules.Rule{{Name: "rule", Value: "/api resMerge://{patch.json}"}})
	valueSet := mustValues(t, []values.Source{{Name: "patch.json", Value: "{}", UpdatedAt: testUpdatedAt}})

	sessionBody, err := RenderSessionBody(ruleSet, valueSet)
	if err != nil {
		t.Fatalf("RenderSessionBody(): %v", err)
	}
	recordBody, err := RenderRecordBody(ruleSet, valueSet, "login")
	if err != nil {
		t.Fatalf("RenderRecordBody(): %v", err)
	}
	if !strings.Contains(sessionBody, "resMerge://{w2x:session:patch.json}") ||
		!strings.Contains(sessionBody, "``` w2x:session:patch.json") {
		t.Fatalf("session body = %q", sessionBody)
	}
	if !strings.Contains(recordBody, "resMerge://{w2x:record:login:patch.json}") ||
		!strings.Contains(recordBody, "``` w2x:record:login:patch.json") {
		t.Fatalf("record body = %q", recordBody)
	}
	if strings.Contains(recordBody, "w2x:session:patch.json") || strings.Contains(sessionBody, "w2x:record:login:patch.json") {
		t.Fatalf("scopes leaked: session=%q record=%q", sessionBody, recordBody)
	}
}

// TestRenderingIsByteDeterministic 同一输入多次运行必须逐字节相同。
func TestRenderingIsByteDeterministic(t *testing.T) {
	ruleSet := mustRules(t, []rules.Rule{
		{Name: "z", Value: "/z resMerge://{v2}"},
		{Name: "a", Value: "/a resMerge://{v1}\n/a statusCode://201"},
	})
	valueSet := mustValues(t, []values.Source{
		{Name: "v2", Value: "two", UpdatedAt: testUpdatedAt},
		{Name: "v1", Value: "`one`", UpdatedAt: testUpdatedAt},
	})
	first, err := RenderSessionBody(ruleSet, valueSet)
	if err != nil {
		t.Fatalf("RenderSessionBody(): %v", err)
	}
	for attempt := 0; attempt < 5; attempt++ {
		again, err := RenderSessionBody(ruleSet, valueSet)
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if again != first {
			t.Fatalf("attempt %d differs:\n%q\n%q", attempt, again, first)
		}
	}
}

// TestLimitBoundariesRender 最大合法输入可渲染；超限输入在构造边界被拒绝。
func TestLimitBoundariesRender(t *testing.T) {
	limits := config.DefaultLimits()

	maxRuleValue := strings.Repeat("x", limits.Rules.ValueBytes)
	ruleSet := mustRules(t, []rules.Rule{{Name: "rule", Value: maxRuleValue}})
	maxValue := strings.Repeat("y", limits.Values.ValueBytes)
	valueSet := mustValues(t, []values.Source{{Name: "value", Value: maxValue, UpdatedAt: testUpdatedAt}})
	body, err := RenderSessionBody(ruleSet, valueSet)
	if err != nil {
		t.Fatalf("max-size render: %v", err)
	}
	if !strings.Contains(body, maxRuleValue) || !strings.Contains(body, maxValue) {
		t.Fatal("max-size content missing from body")
	}
	if len(body) < len(maxRuleValue)+len(maxValue) {
		t.Fatalf("body length = %d", len(body))
	}

	if _, err := rules.NewSet([]rules.Rule{{Name: "rule", Value: maxRuleValue + "x"}}); err == nil {
		t.Fatal("over-limit Rule value accepted")
	}
	if _, err := values.NewSet([]values.Source{{Name: "value", Value: maxValue + "y", UpdatedAt: testUpdatedAt}}); err == nil {
		t.Fatal("over-limit Value accepted")
	}
}

// TestInvalidInputsFailBeforeRendering 覆盖非法 Record name 与非法 canonical 内容。
func TestInvalidInputsFailBeforeRendering(t *testing.T) {
	_, err := RenderRecordBody(mustRules(t, nil), mustValues(t, nil), "Bad")
	if err == nil {
		t.Fatal("invalid record name accepted")
	}
	stable, ok := err.(*protocol.Error)
	if !ok || stable.Code != "RECORD_NAME_INVALID" {
		t.Fatalf("record name error = %v", err)
	}

	// 绕过构造器直接构造非法内容，renderer 必须 fail closed，而不是输出半个正文。
	broken := rules.Set{LastSequence: 2, Rules: []rules.Rule{
		{Name: "b", Priority: 500, Sequence: 2, Value: "b"},
		{Name: "a", Priority: 500, Sequence: 1, Value: "a"},
	}}
	if _, err := RenderRecordBody(broken, mustValues(t, nil), "login"); err != nil {
		t.Fatalf("unsorted rules should be canonicalized: %v", err)
	}
	broken.Rules = append(broken.Rules, rules.Rule{Name: "a", Value: "duplicate"})
	if _, err := RenderRecordBody(broken, mustValues(t, nil), "login"); err == nil {
		t.Fatal("duplicate rule name accepted by renderer")
	}
}

// TestEqualBodyIsByteExact read-back 不做 trim 或语义比较。
func TestEqualBodyIsByteExact(t *testing.T) {
	expected := "* enable://intercept\n\n# @w2x:rule name=a\nvalue\n# @w2x:end name=a\n"
	if !EqualBody(expected, expected) {
		t.Fatal("identical bodies differ")
	}
	for _, actual := range []string{
		expected + "\n",
		expected + " ",
		strings.TrimSuffix(expected, "\n"),
		" " + expected,
		strings.ReplaceAll(expected, "\n", "\r\n"),
	} {
		if EqualBody(actual, expected) {
			t.Fatalf("non-identical body accepted: %q", actual)
		}
	}
}

// renderSessionRule 渲染单条 Session Rule 并取回 Rule value 部分。
func renderSessionRule(t *testing.T, value string) string {
	t.Helper()
	body, err := RenderSessionBody(mustRules(t, []rules.Rule{{Name: "rule", Value: value}}), mustValues(t, nil))
	if err != nil {
		t.Fatalf("RenderSessionBody(): %v", err)
	}
	return ruleBody(t, body, "rule")
}

// renderRecordRule 渲染单条 Record Rule 并取回 Rule value 部分。
func renderRecordRule(t *testing.T, value string, recordName string) string {
	t.Helper()
	body, err := RenderRecordBody(mustRules(t, []rules.Rule{{Name: "rule", Value: value}}), mustValues(t, nil), recordName)
	if err != nil {
		t.Fatalf("RenderRecordBody(): %v", err)
	}
	return ruleBody(t, body, "rule")
}

// ruleBody 从完整正文中取出指定 Rule 的展开后正文。
func ruleBody(t *testing.T, body string, ruleName string) string {
	t.Helper()
	start := config.ManagedMarkerPrefix + "rule name=" + ruleName + "\n"
	from := strings.Index(body, start)
	if from == -1 {
		t.Fatalf("rule %q not found in %q", ruleName, body)
	}
	from += len(start)
	end := "\n" + config.ManagedMarkerPrefix + "end name=" + ruleName
	to := strings.Index(body[from:], end)
	if to == -1 {
		t.Fatalf("end marker for %q not found", ruleName)
	}
	return body[from : from+to]
}

// mustRules 用生产默认 limits 建立 canonical RuleSet。
func mustRules(t *testing.T, source []rules.Rule) rules.Set {
	t.Helper()
	set, err := rules.NewSet(source)
	if err != nil {
		t.Fatalf("rules.NewSet(): %v", err)
	}
	return set
}

// mustValues 用生产默认 limits 建立 canonical ValueSet。
func mustValues(t *testing.T, source []values.Source) values.Set {
	t.Helper()
	set, err := values.NewSet(source)
	if err != nil {
		t.Fatalf("values.NewSet(): %v", err)
	}
	return set
}
