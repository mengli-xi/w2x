package config

import (
	"errors"
	"testing"

	"w2x/internal/protocol"
)

// TestDefaultLimitsMatchCheckpoint2Contract 固定检查点 2 的 domain 默认值。
//
// 这些数字确定 RULE_LIMIT_EXCEEDED / VALUE_LIMIT_EXCEEDED 的输入边界，不应无意改变。
func TestDefaultLimitsMatchCheckpoint2Contract(t *testing.T) {
	limits := DefaultLimits()
	if limits.Rules.ApplyFileBytes != 2*1024*1024 ||
		limits.Rules.ValueBytes != 64*1024 ||
		limits.Rules.RulesPerScope != 256 ||
		limits.Rules.RuleSetBytes != 1024*1024 {
		t.Fatalf("rule limits = %+v", limits.Rules)
	}
	if limits.Values.ValueBytes != 512*1024 ||
		limits.Values.ValuesPerScope != 64 ||
		limits.Values.ValueSetBytes != 1024*1024 {
		t.Fatalf("value limits = %+v", limits.Values)
	}
}

// TestResolveUsesDefaultsAndRejectsBadOverrides 覆盖 limits 注入的生产装配边界。
func TestResolveUsesDefaultsAndRejectsBadOverrides(t *testing.T) {
	resolved, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve(): %v", err)
	}
	if resolved != DefaultLimits() {
		t.Fatalf("resolved = %+v", resolved)
	}

	custom := DefaultLimits()
	custom.Rules.RulesPerScope = 7
	resolved, err = Resolve(custom)
	if err != nil || resolved != custom {
		t.Fatalf("custom resolve = %+v, %v", resolved, err)
	}

	if _, err := Resolve(custom, custom); err == nil {
		t.Fatal("multiple overrides accepted")
	} else if stable := stableError(t, err); stable.Code != "W2X_LIMITS_INVALID" || stable.Category != protocol.CategoryInternal {
		t.Fatalf("multiple overrides error = %+v", stable)
	}

	zero := Limits{}
	_, err = Resolve(zero)
	if err == nil {
		t.Fatal("zero limits accepted")
	}
	stable := stableError(t, err)
	if stable.Details["field"] != "rules.applyFileBytes" || stable.Details["reason"] != "not-positive" {
		t.Fatalf("zero limits details = %+v", stable.Details)
	}

	crossed := DefaultLimits()
	crossed.Rules.RuleSetBytes = crossed.Rules.ValueBytes - 1
	_, err = Resolve(crossed)
	if err == nil {
		t.Fatal("cross-constraint violation accepted")
	}
	stable = stableError(t, err)
	if stable.Details["field"] != "rules.ruleSetBytes" || stable.Details["reason"] != "cross-constraint" ||
		stable.Details["dependency"] != "rules.valueBytes" {
		t.Fatalf("cross-constraint details = %+v", stable.Details)
	}
}

// TestJSONBytesDisablesHTMLEscaping 保证容量测量与实际 canonical 正文一致。
func TestJSONBytesDisablesHTMLEscaping(t *testing.T) {
	type wire struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	document := `[{"name":"a","value":"<&>"}]`
	bytes, err := JSONBytes([]wire{{Name: "a", Value: "<&>"}})
	if err != nil {
		t.Fatalf("JSONBytes(): %v", err)
	}
	if bytes != len(document) {
		t.Fatalf("bytes = %d, want %d", bytes, len(document))
	}
	if _, err := JSONBytes(func() {}); err == nil {
		t.Fatal("unencodable value accepted")
	}

	// JSON.stringify 在现代 V8 中保留 U+2028/U+2029 字面量；Go 编码器会转义它们。容量测量
	// 必须按 canonical JSON 的字面字符计量字节数。
	lineSeparator := []string{"a\u2028b\u2029c"}
	if bytes, err := JSONBytes(lineSeparator); err != nil || bytes != len("[\"a\u2028b\u2029c\"]") {
		t.Fatalf("line separator bytes = %d, %v", bytes, err)
	}
	// 正文里字面的 `\u2028` 不是行分隔符，不能被“反替换”少算字节。
	literalEscape := []string{`\u2028`}
	if bytes, err := JSONBytes(literalEscape); err != nil || bytes != len(`["\\u2028"]`) {
		t.Fatalf("literal escape bytes = %d, %v", bytes, err)
	}
}

// stableError 提取稳定错误对象。
func stableError(t *testing.T, err error) *protocol.Error {
	t.Helper()
	var stable *protocol.Error
	if !errors.As(err, &stable) {
		t.Fatalf("error is not *protocol.Error: %v", err)
	}
	return stable
}
