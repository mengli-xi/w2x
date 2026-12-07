package filter

import (
	"context"
	"testing"
)

// TestCompileMalformedRegexNeverPanics 覆盖预扫在畸形正则上的健壮性。
//
// 预扫是「不命中就交给 Go 判定」的词法扫描，因此它自己绝不能 panic：
// 一次 panic 会让整条 search 变成 internal error，而不是可诊断的 usage 错误。
func TestCompileMalformedRegexNeverPanics(t *testing.T) {
	malformed := []string{
		")",
		"())",
		"(((",
		")(",
		"(",
		"[",
		"[]",
		"[^",
		"[^]",
		"]",
		"\\",
		"\\Q",
		"\\Q\\",
		"\\x{",
		"\\p{",
		"{",
		"{1001}",
		"}",
		"a{",
		"a{}",
		"a{,}",
		"a{1,}",
		"a{1}{2}",
		"*",
		"**",
		"?",
		"|",
		"||",
		"a|",
		"|a",
		"(?",
		"(?<",
		"(?<=",
		"(?P<",
		"(?P<n",
		"(" + "a{1000}" + "){1000}",
		"((a{100}){100}){100}",
		"a{99999999999999999999999999}",
		"a{1,99999999999999999999999999}",
		"\\1", "\\9", "\\10", "\\8",
		"\\k", "\\k<", "\\k<>",
		"\\u", "\\u{", "\\u{}",
		"\\c", "\\cA",
		"\\Z", "\\e",
		"[\\1]", "[\\u0041]", "[]a]", "[^]]",
	}
	for _, source := range malformed {
		// 只要求不 panic：合法与非法都可以，随后 Go 的解析给出结论。
		_, _ = Compile("m:/"+escapeSlash(source)+"/", Options{})
		_, _ = scanUnsupportedRegex(source)
	}
}

// escapeSlash 把源码里的 `/` 转义，保证它作为一个完整正则字面量传进解析器。
func escapeSlash(source string) string {
	out := make([]byte, 0, len(source))
	for index := 0; index < len(source); index++ {
		if source[index] == '/' {
			out = append(out, '\\')
		}
		out = append(out, source[index])
	}
	return string(out)
}

// FuzzCompileNeverPanics 用 fuzz 种子覆盖解析、预扫与求值的健壮性。
//
// 平时（make check）只跑种子；需要深入探索时用 `go test -fuzz=FuzzCompileNeverPanics`。
func FuzzCompileNeverPanics(f *testing.F) {
	seeds := []string{
		"m:post",
		"m:get,post",
		"s:4xx,500",
		`s:"5XX"`,
		"s:50",
		"m:get,",
		`m:"po st"`,
		"(a && b) || c",
		`reqH:"x: y"`,
		"m:/^post$/i",
		"resB:/fallback/",
		"https://example.test/path",
		"((((a))))",
		"&&",
		"||",
		"m:",
		"/",
		"//",
		"///",
		"a && b && c",
		"\\",
		"(\x00)",
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	fields := completeCapture()
	f.Fuzz(func(t *testing.T, source string) {
		compiled, err := Compile(source, Options{})
		if err != nil {
			return
		}
		compiled.Pushdown()
		// 求值同样不能 panic；超时/取消以外的错误都不该出现。
		if _, err := compiled.Evaluate(context.Background(), fields); err != nil {
			t.Fatalf("evaluate %q: %v", source, err)
		}
	})
}
