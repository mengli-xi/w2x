package name

import (
	"errors"
	"strings"
	"testing"

	"w2x/internal/protocol"
)

// TestValidRuleNameBoundaries 固定 Rule/Value name 的文法边界。
func TestValidRuleNameBoundaries(t *testing.T) {
	valid := []string{"a", strings.Repeat("a", 64), "a.0_b-c9", "550e8400-e29b-41d4-a716-446655440000"}
	for _, candidate := range valid {
		if !ValidRuleName(candidate) {
			t.Fatalf("ValidRuleName(%q) = false", candidate)
		}
	}
	invalid := []string{"", strings.Repeat("a", 65), "Uppercase", ".start", "end-", "a space", "a:b", "a/b"}
	for _, candidate := range invalid {
		if ValidRuleName(candidate) {
			t.Fatalf("ValidRuleName(%q) = true", candidate)
		}
	}
}

// TestValidRecordNameRejectsUUIDShape 区分文法合法与语义保留。
func TestValidRecordNameRejectsUUIDShape(t *testing.T) {
	for _, candidate := range []string{"login", "a", strings.Repeat("a", 64), "perf-c", "a0-b"} {
		if !ValidRecordName(candidate) {
			t.Fatalf("ValidRecordName(%q) = false", candidate)
		}
	}
	for _, candidate := range []string{
		"",
		strings.Repeat("a", 65),
		"Login",
		"perf_c",
		"perf.c",
		".start",
		"end-",
		"550e8400-e29b-41d4-a716-446655440000",
	} {
		if ValidRecordName(candidate) {
			t.Fatalf("ValidRecordName(%q) = true", candidate)
		}
	}
	// 只有 UUID v4 形状被保留；其他 UUID 形状与普通 name 一样合法。
	if !ValidRecordName("550e8400-e29b-11d4-a716-446655440000") {
		t.Fatal("non-v4 UUID shape rejected")
	}
}

// TestNameErrorsCarryStableDetails 检查对外错误 code 与 details。
func TestNameErrorsCarryStableDetails(t *testing.T) {
	cases := []struct {
		err      error
		code     string
		category protocol.Category
		details  protocol.Object
	}{
		{RuleNameInvalidError(), "RULE_NAME_INVALID", protocol.CategoryUsage, protocol.Object{"pattern": RuleNamePattern}},
		{ValueNameInvalidError(), "VALUE_NAME_INVALID", protocol.CategoryUsage, protocol.Object{"pattern": RuleNamePattern, "reserved": ReservedValueName}},
		{RecordNameInvalidError(), "RECORD_NAME_INVALID", protocol.CategoryUsage, protocol.Object{"pattern": RecordNamePattern}},
	}
	for _, item := range cases {
		var stable *protocol.Error
		if !errors.As(item.err, &stable) {
			t.Fatalf("%v is not a stable error", item.err)
		}
		if stable.Code != item.code || stable.Category != item.category || stable.Message == "" {
			t.Fatalf("error = %+v", stable)
		}
		for key, want := range item.details {
			if stable.Details[key] != want {
				t.Fatalf("%s details[%q] = %v", item.code, key, stable.Details[key])
			}
		}
	}
}
