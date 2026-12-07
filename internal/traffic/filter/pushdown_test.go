package filter

import (
	"context"
	"strings"
	"testing"
	"unicode"
)

// mustPushdown 编译表达式并返回下推结果。
func mustPushdown(t *testing.T, source string) Pushdown {
	t.Helper()
	compiled, err := Compile(source, Options{})
	if err != nil {
		t.Fatalf("compile %q: %v", source, err)
	}
	return compiled.Pushdown()
}

// TestPushdownPositives 覆盖可以下推的情形。
func TestPushdownPositives(t *testing.T) {
	cases := []struct {
		source string
		field  Field
		url    string
	}{
		// 裸 pattern 匹配 url；针里的 'i' 会被切开，取最长的安全片段。
		{"https://api.example.test/v1/orders", FieldURL, ".example.test/v1/orders"},
		{"api.example.com", FieldURL, ".example.com"},
		// d: 推出的 host 子串同样是必要条件。
		{"d:api.example.test", FieldDomain, ".example.test"},
		// 合取里挑最长的一条：选择性更好，仍然是必要条件。
		{`"short.test" && "much-longer.example.test"`, FieldURL, "much-longer.example.test"},
		// 括号嵌套的合取一样可以取。
		{"(d:api.example.test && m:post) && (s:201 || s:500)", FieldDomain, ".example.test"},
		// 单条谓词本身就是必要条件。
		{`m:post && "orders"`, FieldURL, "orders"},
	}
	for _, testCase := range cases {
		pushdown := mustPushdown(t, testCase.source)
		if !pushdown.Applied {
			t.Fatalf("%q 未下推，reason=%q", testCase.source, pushdown.Reason)
		}
		if pushdown.URL != testCase.url || pushdown.Field != testCase.field {
			t.Fatalf("%q pushdown = (%q, %q), want (%q, %q)",
				testCase.source, pushdown.URL, pushdown.Field, testCase.url, testCase.field)
		}
	}
}

// TestPushdownRejections 覆盖每一类不能下推的反例。
func TestPushdownRejections(t *testing.T) {
	cases := []struct {
		source string
		reason string
	}{
		// 析取：任一分支命中即可，单个条件会漏。
		{`"a.test" || "b.test"`, ReasonDisjunction},
		{`m:get || "a.test"`, ReasonDisjunction},
		// url/域名条件只有正则。
		{`/api\/v[0-9]+/`, ReasonRegexPattern},
		{`d:/example/`, ReasonRegexPattern},
		// 根本不是 url/domain 字段。
		{`m:post && s:201`, ReasonNoURLSubstring},
		{`m:get,post && s:4xx,500`, ReasonNoURLSubstring},
		{`s:5xx`, ReasonNoURLSubstring},
		{`resB:fallback`, ReasonNoURLSubstring},
		{`m:/post/`, ReasonNoURLSubstring},
		// 空条件等于不过滤，推了也没有筛选效果。
		{`""`, ReasonEmptyNeedle},
		{`"   "`, ReasonEmptyNeedle},
		// 针里只有非 ASCII 或只有 'i'：无法保证 Whistle 侧的小写文本也命中。
		{`"日本"`, ReasonCaseFolding},
		{`"iii"`, ReasonCaseFolding},
	}
	for _, testCase := range cases {
		pushdown := mustPushdown(t, testCase.source)
		if pushdown.Applied {
			t.Fatalf("%q 不该下推，pushdown = %+v", testCase.source, pushdown)
		}
		if pushdown.Reason != testCase.reason {
			t.Fatalf("%q reason = %q, want %q", testCase.source, pushdown.Reason, testCase.reason)
		}
		if pushdown.URL != "" {
			t.Fatalf("%q 未下推但带回了 url=%q", testCase.source, pushdown.URL)
		}
	}
}

// TestPushdownNeedleIsSafeSubstring 校验下推的针总是原针（小写后）的安全片段。
func TestPushdownNeedleIsSafeSubstring(t *testing.T) {
	for _, source := range []string{
		`"API.Example.test/v1"`,
		`"a b c"`,
		`"  padded  "`,
		`"ünïcode/example.test"`,
		`"https://İstanbul.example/x"`,
	} {
		compiled, err := Compile(source, Options{})
		if err != nil {
			t.Fatalf("compile %q: %v", source, err)
		}
		pushdown := compiled.Pushdown()
		if !pushdown.Applied {
			t.Fatalf("%q 未下推，reason=%q", source, pushdown.Reason)
		}
		original := strings.ToLower(compiled.Root().Predicate.Pattern.Substring)
		if !strings.Contains(original, pushdown.URL) {
			t.Fatalf("%q 的针 %q 不是原针 %q 的子串", source, pushdown.URL, original)
		}
		for _, r := range pushdown.URL {
			if r == unstableNeedleByte || r >= 0x80 {
				t.Fatalf("%q 的针 %q 含不安全的字符 %q", source, pushdown.URL, r)
			}
		}
	}
}

// urlFields 只提供 url 与 domain，用于验证下推的超集性质。
type urlFields struct{ rawURL string }

// FieldValue 实现 Fields。
func (f urlFields) FieldValue(field Field) FieldValue {
	switch field {
	case FieldURL:
		return AvailableField(f.rawURL)
	case FieldDomain:
		return AvailableField(hostOf(f.rawURL))
	default:
		return UnavailableField()
	}
}

// hostOf 从 URL 里粗取 host（只用于测试 fixture）。
func hostOf(rawURL string) string {
	rest := rawURL
	if index := strings.Index(rest, "://"); index >= 0 {
		rest = rest[index+3:]
	}
	if index := strings.IndexAny(rest, "/?#"); index >= 0 {
		rest = rest[:index]
	}
	if index := strings.LastIndex(rest, ":"); index >= 0 {
		rest = rest[:index]
	}
	return rest
}

// TestPushdownIsSuperset 校验「w2x 命中 ⇒ Whistle 命中」。
//
// Whistle 侧按 data-server.js 的 checkHeader 建模：小写文本里找小写子串，或找
// encodeURIComponent(子串) 的小写形式；HTTPS 记录文本带 tunnel:// 前缀（只会更宽）。
func TestPushdownIsSuperset(t *testing.T) {
	sources := []string{
		`"api.example.test"`,
		`"API"`,
		`"example.test/v1"`,
		`d:api.example.test`,
		`"İstanbul"`,
		`"a b"`,
		`"tunnel://"`,
		`"https://api"`,
		`"aΣb"`,
		`"K"`,
	}
	urls := []string{
		"https://api.example.test/v1/orders",
		"https://API.EXAMPLE.TEST/v1",
		"https://api.example.test/İstanbul",
		"https://istanbul.example.test/",
		"https://İP.example.test/x",
		"https://example.test/v1?q=a%20b",
		"https://example.test/v1?q=a b",
		"tunnel://api.example.test:443",
		"https://aΣb.example.test/",
		"https://K.example.test/",
		"https://api.example.test/v1/orders?note=%E6%97%A5%E6%9C%AC",
	}
	checked := 0
	for _, source := range sources {
		compiled, err := Compile(source, Options{})
		if err != nil {
			t.Fatalf("compile %q: %v", source, err)
		}
		pushdown := compiled.Pushdown()
		if !pushdown.Applied {
			continue
		}
		for _, url := range urls {
			evaluation, err := compiled.Evaluate(context.Background(), urlFields{rawURL: url})
			if err != nil {
				t.Fatalf("evaluate %q on %q: %v", source, url, err)
			}
			if evaluation.Value != TruthTrue {
				continue
			}
			checked++
			if !whistleURLConditionMatches(url, pushdown.URL) {
				t.Fatalf("w2x 命中但 Whistle 漏掉: filter=%q pushdown=%q url=%q", source, pushdown.URL, url)
			}
		}
	}
	if checked < 5 {
		t.Fatalf("超集性质只验证了 %d 组，测试 fixture 覆盖不足", checked)
	}
}

// TestPushdownSkipsUnstableNeedlePrefix 说明为什么下推针要避开 'i'。
//
// 直接下推 "ip" 时，URL 里的 U+0130 让 Go 的小写文本含 "ip"，而 JS 的小写文本是
// "i\u0307p"：Whistle 会漏掉这条 w2x 命中的请求。切开后下推 "p" 就不会漏。
func TestPushdownSkipsUnstableNeedlePrefix(t *testing.T) {
	url := "https://İP.example.test/x"
	if whistleURLConditionMatches(url, "ip") {
		t.Fatal("fixture 前提不成立：Whistle 模型认为未切分的针 ip 命中")
	}
	pushdown := mustPushdown(t, `"ip"`)
	if !pushdown.Applied || pushdown.URL != "p" {
		t.Fatalf("pushdown = %+v, want needle p", pushdown)
	}
	if !whistleURLConditionMatches(url, pushdown.URL) {
		t.Fatalf("下推针 %q 必须让 Whistle 命中 %q", pushdown.URL, url)
	}
}

// jsToLowerCase 近似 JS 的 toLowerCase，覆盖 Go 简单映射会与之不同的已知码点。
//
// 只需要覆盖测试 fixture 用到的差异：U+0130 折成 "i"+U+0307，希腊大写 Σ 按 Final_Sigma
// 规则可能折成 ς。其余码点用 unicode.ToLower 与 JS 一致。
func jsToLowerCase(s string) string {
	runes := []rune(s)
	var builder strings.Builder
	for index, r := range runes {
		switch {
		case r == '\u0130':
			builder.WriteString("i\u0307")
		case r == '\u03a3':
			previousIsLetter := index > 0 && unicode.IsLetter(runes[index-1])
			nextIsLetter := index+1 < len(runes) && unicode.IsLetter(runes[index+1])
			if previousIsLetter && !nextIsLetter {
				builder.WriteRune('\u03c2')
			} else {
				builder.WriteRune('\u03c3')
			}
		default:
			builder.WriteRune(unicode.ToLower(r))
		}
	}
	return builder.String()
}

// whistleURLConditionMatches 复刻 Whistle 的 url 过滤：小写子串或 encodeURIComponent 形式。
func whistleURLConditionMatches(rawURL, needle string) bool {
	lowered := jsToLowerCase(strings.TrimSpace(needle))
	if lowered == "" {
		// 空 url 参数在 formatFilter 里不会被设置，等于不过滤。
		return true
	}
	text := jsToLowerCase("tunnel://" + rawURL)
	return strings.Contains(text, lowered) || strings.Contains(text, jsToLowerCase(encodeURIComponent(lowered)))
}

// encodeURIComponent 是 JS encodeURIComponent 的最小实现（只用于测试模型）。
func encodeURIComponent(value string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	var builder strings.Builder
	for index := 0; index < len(value); index++ {
		c := value[index]
		if strings.IndexByte(unreserved, c) >= 0 {
			builder.WriteByte(c)
			continue
		}
		builder.WriteString("%")
		const hex = "0123456789ABCDEF"
		builder.WriteByte(hex[c>>4])
		builder.WriteByte(hex[c&0x0f])
	}
	return builder.String()
}
