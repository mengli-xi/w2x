package text

import "testing"

// TestNormalizeLineEndingsOnlyFoldsCR 检查只折叠行结束符，其他字节原样保留。
func TestNormalizeLineEndingsOnlyFoldsCR(t *testing.T) {
	cases := map[string]string{
		"a\r\nb":      "a\nb",
		"a\rb":        "a\nb",
		"a\nb":        "a\nb",
		"a\r\n\r\n":   "a\n\n",
		"  一\r\n二\r":  "  一\n二\n",
		"\ufeffa\r\n": "\ufeffa\n",
		"no-cr":       "no-cr",
		"":            "",
	}
	for input, want := range cases {
		if got := NormalizeLineEndings(input); got != want {
			t.Fatalf("NormalizeLineEndings(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestIsWhitespaceMatchesECMAScript 固定与 Whistle/Node 一致的空白集合。
func TestIsWhitespaceMatchesECMAScript(t *testing.T) {
	spaces := []rune{'\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2000', '\u200a', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff'}
	for _, r := range spaces {
		if !IsWhitespace(r) {
			t.Fatalf("IsWhitespace(%U) = false", r)
		}
	}
	nonSpaces := []rune{'a', '0', '_', '\u0085', '\u200b', '\u180e', '\u00ad'}
	for _, r := range nonSpaces {
		if IsWhitespace(r) {
			t.Fatalf("IsWhitespace(%U) = true", r)
		}
	}
}

// TestIsBlankUsesECMAScriptWhitespace 覆盖 Rule value 的 whitespace-only 判据。
func TestIsBlankUsesECMAScriptWhitespace(t *testing.T) {
	blank := []string{"", "   ", "\t\r\n", "\ufeff", "\u00a0\ufeff"}
	for _, value := range blank {
		if !IsBlank(value) {
			t.Fatalf("IsBlank(%q) = false", value)
		}
	}
	notBlank := []string{"a", " \u0085 ", "\u200b"}
	for _, value := range notBlank {
		if IsBlank(value) {
			t.Fatalf("IsBlank(%q) = true", value)
		}
	}
}
