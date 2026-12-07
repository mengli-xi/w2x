package filter

import (
	"errors"
	"strings"
	"testing"

	"w2x/internal/protocol"
)

// requireCode 断言错误是带指定 code 的稳定错误，并返回它以便进一步检查 details。
func requireCode(t *testing.T, err error, code string) *protocol.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", code)
	}
	var stable *protocol.Error
	if !errors.As(err, &stable) {
		t.Fatalf("expected *protocol.Error, got %T: %v", err, err)
	}
	if stable.Code != code {
		t.Fatalf("code = %q, want %q", stable.Code, code)
	}
	return stable
}

// nestedGroup 构造 depth 层嵌套括号包住的表达式。
func nestedGroup(depth int, inner string) string {
	return strings.Repeat("(", depth) + inner + strings.Repeat(")", depth)
}

// flatPredicates 构造 count 条平铺谓词，用 op 连接。
func flatPredicates(count int, op, predicate string) string {
	parts := make([]string, count)
	for index := range parts {
		parts[index] = predicate
	}
	return strings.Join(parts, op)
}

// TestParsePrecedenceAndParentheses 校验 && 优先于 ||，以及括号改变分组。
func TestParsePrecedenceAndParentheses(t *testing.T) {
	precedence, err := Compile("m:get || m:post && s:201", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	grouped, err := Compile("(m:get || m:post) && s:500", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	fields := completeCapture()
	if result := mustEvaluate(t, precedence, fields); result.Value != TruthTrue {
		t.Fatalf("precedence result = %v, want true", result.Value)
	}
	if result := mustEvaluate(t, grouped, fields); result.Value != TruthFalse {
		t.Fatalf("grouped result = %v, want false", result.Value)
	}
}

// TestParseSchemeURLIsBarePattern 校验完整 scheme URL 被当成裸 URL 子串，而不是未知字段前缀。
func TestParseSchemeURLIsBarePattern(t *testing.T) {
	compiled, err := Compile("https://api.example.test/v1/orders", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if msg := mustEvaluate(t, compiled, completeCapture()).Value; msg != TruthTrue {
		t.Fatalf("result = %v, want true", msg)
	}
	root := compiled.Root()
	if root.Kind != NodePredicate || root.Predicate.Field != FieldURL {
		t.Fatalf("root = %+v, want url predicate", root)
	}
}

// TestParseUnknownFieldPrefix 校验未注册前缀报 FILTER_FIELD_UNKNOWN 并列出受支持前缀。
func TestParseUnknownFieldPrefix(t *testing.T) {
	for _, source := range []string{"host:api.example.test", "toString:value", "ip:10.0.0.1"} {
		_, err := Parse(source)
		stable := requireCode(t, err, CodeFieldUnknown)
		if stable.Category != protocol.CategoryUsage {
			t.Fatalf("category = %q, want usage", stable.Category)
		}
		if stable.Category.ExitCode() != protocol.ExitUsage {
			t.Fatalf("exit = %d, want %d", stable.Category.ExitCode(), protocol.ExitUsage)
		}
		supported, ok := stable.Details["supported"].([]string)
		if !ok {
			t.Fatalf("supported details = %#v, want []string", stable.Details["supported"])
		}
		want := []string{"d", "m", "s", "reqH", "resH", "reqB", "resB", "b"}
		if strings.Join(supported, ",") != strings.Join(want, ",") {
			t.Fatalf("supported = %v, want %v", supported, want)
		}
	}
}

// TestParseBodyAliasMatchesCanonical 校验 b: 与 reqB: 完全等价。
func TestParseBodyAliasMatchesCanonical(t *testing.T) {
	alias, err := Parse("b:sample_feature_color")
	if err != nil {
		t.Fatalf("parse alias: %v", err)
	}
	canonical, err := Parse("reqB:sample_feature_color")
	if err != nil {
		t.Fatalf("parse canonical: %v", err)
	}
	if alias.Predicate.Field != FieldReqBody || canonical.Predicate.Field != FieldReqBody {
		t.Fatalf("fields = %q/%q, want %q", alias.Predicate.Field, canonical.Predicate.Field, FieldReqBody)
	}
	if alias.Predicate.Pattern.Substring != canonical.Predicate.Pattern.Substring {
		t.Fatalf("patterns differ: %q vs %q", alias.Predicate.Pattern.Substring, canonical.Predicate.Pattern.Substring)
	}
}

// TestParseRegexLiteralRecognition 校验只有完整合法的 /.../flags 才被当成正则。
func TestParseRegexLiteralRecognition(t *testing.T) {
	bare, err := Compile("/api/login", Options{})
	if err != nil {
		t.Fatalf("compile bare: %v", err)
	}
	if bare.ContainsRegex() {
		t.Fatal("/api/login must stay a substring, not a regex")
	}
	if msg := mustEvaluate(t, bare, completeCapture()).Value; msg != TruthFalse {
		t.Fatalf("bare result = %v, want false", msg)
	}

	for _, source := range []string{"m:/post/g", "m:/post/ii", "m:/post/y", "m:/post/d"} {
		_, err := Compile(source, Options{})
		requireCode(t, err, CodeSyntaxInvalid)
	}

	regex, err := Compile("m:/^post$/imsu", Options{})
	if err != nil {
		t.Fatalf("compile regex: %v", err)
	}
	if !regex.ContainsRegex() {
		t.Fatal("/^post$/imsu must be a regex predicate")
	}
	if msg := mustEvaluate(t, regex, completeCapture()).Value; msg != TruthTrue {
		t.Fatalf("regex result = %v, want true", msg)
	}
}

// TestParseQuotedPattern 校验引号内保留空白与转义。
func TestParseQuotedPattern(t *testing.T) {
	quoted, err := Compile(`reqH:"x-request-id: request-1"`, Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if msg := mustEvaluate(t, quoted, completeCapture()).Value; msg != TruthTrue {
		t.Fatalf("quoted result = %v, want true", msg)
	}
	escaped, err := Compile(`"a\"b"`, Options{})
	if err != nil {
		t.Fatalf("compile escaped: %v", err)
	}
	if got := escaped.Root().Predicate.Pattern.Substring; got != `a"b` {
		t.Fatalf("escaped substring = %q, want %q", got, `a"b`)
	}
	_, err = Compile(`"unterminated`, Options{})
	requireCode(t, err, CodeSyntaxInvalid)
}

// TestParseStructuralErrors 校验各种结构性错误都是 FILTER_SYNTAX_INVALID。
func TestParseStructuralErrors(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"&& a",
		"a &&",
		"a ||",
		"(a",
		"a)",
		"()",
		"(a || )",
		"a && || b",
		"a b",
		"reqH:",
	}
	for _, source := range cases {
		_, err := Parse(source)
		if err == nil {
			t.Fatalf("source %q must be rejected", source)
		}
		requireCode(t, err, CodeSyntaxInvalid)
	}
}

// TestParseLimits 校验每项固定上限：恰好等于上限通过，超出一位被拒。
func TestParseLimits(t *testing.T) {
	// 表达式总字节：8192 通过，8193 拒绝。
	if _, err := Parse(strings.Repeat("a", MaxExpressionBytes)); err != nil {
		t.Fatalf("exact byte limit must pass: %v", err)
	}
	_, err := Parse(strings.Repeat("a", MaxExpressionBytes+1))
	stable := requireCode(t, err, CodeLimitExceeded)
	if stable.Details["limit"] != LimitExpressionBytes || stable.Details["maximum"] != MaxExpressionBytes {
		t.Fatalf("details = %#v", stable.Details)
	}

	// 括号深度：16 通过，17 拒绝。
	if _, err := Parse(nestedGroup(MaxASTDepth, "a")); err != nil {
		t.Fatalf("exact depth limit must pass: %v", err)
	}
	_, err = Parse(nestedGroup(MaxASTDepth+1, "a"))
	requireLimit(t, err, LimitASTDepth, MaxASTDepth)

	// 谓词数量：32 通过，33 拒绝。
	if _, err := Parse(flatPredicates(MaxPredicates, " && ", "m:post")); err != nil {
		t.Fatalf("exact predicate limit must pass: %v", err)
	}
	_, err = Parse(flatPredicates(MaxPredicates+1, " && ", "m:post"))
	requireLimit(t, err, LimitPredicates, MaxPredicates)

	// 正则谓词数量：8 通过，9 拒绝。
	if _, err := Parse(flatPredicates(MaxRegexPredicates, " || ", "m:/post/")); err != nil {
		t.Fatalf("exact regex predicate limit must pass: %v", err)
	}
	_, err = Parse(flatPredicates(MaxRegexPredicates+1, " || ", "m:/post/"))
	requireLimit(t, err, LimitRegexPredicates, MaxRegexPredicates)

	// 单个正则源码：512 通过，513 拒绝。
	if _, err := Parse("m:/" + strings.Repeat("a", MaxRegexSourceBytes) + "/"); err != nil {
		t.Fatalf("exact regex source limit must pass: %v", err)
	}
	_, err = Parse("m:/" + strings.Repeat("a", MaxRegexSourceBytes+1) + "/")
	requireLimit(t, err, LimitRegexSource, MaxRegexSourceBytes)
}

// TestParseTokenLimit 校验 token 上限：255 个 token 通过，257 个被拒。
//
// token 数总是奇数（谓词数 + 运算符数 + 2×括号数），因此「恰好等于 256」不可构造；
// 这里用 255 与 257 夹住上限。
func TestParseTokenLimit(t *testing.T) {
	// 8 条谓词 + 7 个 && + 括号：总 token = 8 + 7 + 2×parens。
	predicates := func(parens [8]int) string {
		parts := make([]string, len(parens))
		for index, depth := range parens {
			parts[index] = nestedGroup(depth, "a")
		}
		return strings.Join(parts, " && ")
	}
	// token 数 = 8 条谓词 + 7 个 && + 2×括号数。
	if tokens := 8 + 7 + 2*8*15; tokens != 255 {
		t.Fatalf("fixture tokens = %d, want 255", tokens)
	}
	if _, err := Parse(predicates([8]int{15, 15, 15, 15, 15, 15, 15, 15})); err != nil {
		t.Fatalf("255 tokens must pass: %v", err)
	}
	if tokens := 8 + 7 + 2*(7*15+16); tokens != 257 {
		t.Fatalf("fixture tokens = %d, want 257", tokens)
	}
	_, err := Parse(predicates([8]int{16, 15, 15, 15, 15, 15, 15, 15}))
	requireLimit(t, err, LimitTokens, MaxTokens)
}

// TestParseBalancedFlatPredicates 校验 32 条平铺谓词不会因为左深链被判超深。
func TestParseBalancedFlatPredicates(t *testing.T) {
	source := flatPredicates(MaxPredicates, " && ", "m:post")
	root, err := Parse(source)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if depth := astDepth(root); depth > MaxASTDepth {
		t.Fatalf("depth = %d, want <= %d", depth, MaxASTDepth)
	}
}

// TestParseWhitespaceMatchesJS 校验空白集合按 JS 的 \s 解析。
func TestParseWhitespaceMatchesJS(t *testing.T) {
	for _, source := range []string{"a\u00a0&&\u00a0b", "a\ufeff||\ufeffb", "a\u2003&& b"} {
		if _, err := Parse(source); err != nil {
			t.Fatalf("source %q must parse: %v", source, err)
		}
	}
}

// requireLimit 断言错误是带指定 limit 与 maximum 的 FILTER_LIMIT_EXCEEDED。
func requireLimit(t *testing.T, err error, limit string, maximum int) {
	t.Helper()
	stable := requireCode(t, err, CodeLimitExceeded)
	if stable.Details["limit"] != limit {
		t.Fatalf("limit = %#v, want %q", stable.Details["limit"], limit)
	}
	if stable.Details["maximum"] != maximum {
		t.Fatalf("maximum = %#v, want %d", stable.Details["maximum"], maximum)
	}
}
