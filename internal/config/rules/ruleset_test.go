package rules

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"w2x/internal/config"
	"w2x/internal/protocol"
)

// TestNormalizeValueFoldsLineEndingsOnly 固定 Rule value 的规范化边界。
func TestNormalizeValueFoldsLineEndingsOnly(t *testing.T) {
	got, err := NormalizeValue("  首行  \r\n尾行\t\r")
	if err != nil {
		t.Fatalf("NormalizeValue(): %v", err)
	}
	if want := "  首行  \n尾行\t\n"; got != want {
		t.Fatalf("value = %q, want %q", got, want)
	}
}

// TestNormalizeValueRejectsInvalidContent 覆盖 blank/NUL/marker/非法 UTF-8。
func TestNormalizeValueRejectsInvalidContent(t *testing.T) {
	cases := []struct {
		value  string
		reason string
	}{
		{"   ", ValueReasonBlank},
		{"\t\r\n", ValueReasonBlank},
		{"\ufeff", ValueReasonBlank}, // JS \s 包含 BOM；Go unicode.IsSpace 不包含
		{"line\u0000tail", ValueReasonNUL},
		{"# @w2x:rule name=inject", ValueReasonManagedMarker},
		{"normal\r# @w2x:end name=inject", ValueReasonManagedMarker},
		{"\xed\xa0\x80", ValueReasonInvalidUTF8}, // 未配对代理项的 UTF-8 编码
	}
	for _, item := range cases {
		_, err := NormalizeValue(item.value)
		if err == nil {
			t.Fatalf("NormalizeValue(%q) accepted", item.value)
		}
		stable := stableError(t, err)
		if stable.Code != CodeValueInvalid || stable.Details["reason"] != item.reason {
			t.Fatalf("NormalizeValue(%q) error = %+v", item.value, stable)
		}
	}
}

// TestNormalizeValueAllowsIndentedMarkersAndOrdinaryComments 区分保留 marker 与普通注释。
func TestNormalizeValueAllowsIndentedMarkersAndOrdinaryComments(t *testing.T) {
	cases := []string{
		"# 普通注释",
		"  # @w2x:not-at-line-start-is-not-the-prefix",
		"*/api/* statusCode://200\n# 尾注释",
	}
	for _, value := range cases {
		if _, err := NormalizeValue(value); err != nil {
			t.Fatalf("NormalizeValue(%q): %v", value, err)
		}
	}
}

// TestNormalizeNameBoundaries 校验固定名称文法边界。
func TestNormalizeNameBoundaries(t *testing.T) {
	valid := []string{"a", strings.Repeat("a", 64), "a.0_b-c9", "550e8400-e29b-41d4-a716-446655440000"}
	for _, candidate := range valid {
		if _, err := NormalizeName(candidate); err != nil {
			t.Fatalf("NormalizeName(%q): %v", candidate, err)
		}
	}
	invalid := []string{"", strings.Repeat("a", 65), "Uppercase", ".start", "end-", "a space"}
	for _, candidate := range invalid {
		_, err := NormalizeName(candidate)
		if err == nil {
			t.Fatalf("NormalizeName(%q) accepted", candidate)
		}
		if stable := stableError(t, err); stable.Code != CodeNameInvalid ||
			stable.Details["pattern"] == nil {
			t.Fatalf("error = %+v", stable)
		}
	}
}

// TestNewSetSortsAndNormalizes 固定 canonical 顺序与重复 name 拒绝。
func TestNewSetSortsAndNormalizes(t *testing.T) {
	set := mustSet(t, []Rule{
		{Name: "z", Value: "first\r\nsecond"},
		{Name: "a", Value: "value"},
	})
	if !reflect.DeepEqual(set.Rules, []Rule{
		{Name: "a", Value: "value", Priority: 500, Sequence: 1},
		{Name: "z", Value: "first\nsecond", Priority: 500, Sequence: 2},
	}) {
		t.Fatalf("rules = %+v", set.Rules)
	}

	left := mustSet(t, []Rule{{Name: "z", Value: "z"}, {Name: "a", Value: "a"}})
	right := mustSet(t, []Rule{{Name: "a", Value: "a"}, {Name: "z", Value: "z"}})
	if !reflect.DeepEqual(left, right) {
		t.Fatalf("same content in different input order differs: %+v vs %+v", left, right)
	}

	_, err := NewSet([]Rule{{Name: "same", Value: "a"}, {Name: "same", Value: "b"}})
	if err == nil {
		t.Fatal("duplicate name accepted")
	}
	if stable := stableError(t, err); stable.Code != protocol.CodeArgumentInvalid ||
		stable.Details["reason"] != ApplyReasonDuplicateKey {
		t.Fatalf("duplicate error = %+v", stable)
	}
}

// TestMutationsAreContentIdempotent 校验 replace/merge/CRUD/clear/reset 的内容幂等性。
func TestMutationsAreContentIdempotent(t *testing.T) {
	original := mustSet(t, []Rule{
		{Name: "base", Value: "base rule"},
		{Name: "same", Value: "old"},
	})
	input := mustSet(t, []Rule{
		{Name: "same", Value: "new"},
		{Name: "extra", Value: "extra rule"},
	})

	replaced, err := Apply(original, input, ApplyReplace)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if !replaced.Changed || replaced.Changes != (Changes{Added: 1, Updated: 1, Removed: 1}) {
		t.Fatalf("replace = %+v", replaced)
	}
	wantReplace := input
	wantReplace.Rules = append([]Rule(nil), input.Rules...)
	for i := range wantReplace.Rules {
		wantReplace.Rules[i].Sequence += original.LastSequence
	}
	wantReplace.LastSequence += original.LastSequence
	if !reflect.DeepEqual(replaced.Set, wantReplace) {
		t.Fatalf("replace set = %+v", replaced.Set)
	}

	merged, err := Apply(original, input, ApplyMerge)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !merged.Changed || merged.Changes != (Changes{Added: 1, Updated: 1, Removed: 0, Unchanged: 1}) {
		t.Fatalf("merge = %+v", merged)
	}
	if want := (Set{LastSequence: 3, Rules: []Rule{
		{Name: "base", Value: "base rule", Priority: 500, Sequence: 1},
		{Name: "extra", Value: "extra rule", Priority: 500, Sequence: 3},
		{Name: "same", Value: "new", Priority: 500, Sequence: 2},
	}}); !reflect.DeepEqual(merged.Set, want) {
		t.Fatalf("merged set = %+v", merged.Set)
	}

	sameReplace, err := Apply(original, original, ApplyReplace)
	if err != nil {
		t.Fatalf("same replace: %v", err)
	}
	if sameReplace.Changed || sameReplace.Changes != (Changes{Unchanged: 2}) {
		t.Fatalf("same replace = %+v", sameReplace)
	}
	emptyMerge, err := Apply(original, mustSet(t, nil), ApplyMerge)
	if err != nil {
		t.Fatalf("empty merge: %v", err)
	}
	if emptyMerge.Changed || emptyMerge.Changes != (Changes{Unchanged: 2}) {
		t.Fatalf("empty merge = %+v", emptyMerge)
	}

	added, err := Add(original, Rule{Name: "next", Value: "n"})
	if err != nil || !added.Changed || added.Changes != (Changes{Added: 1, Unchanged: 2}) {
		t.Fatalf("add = %+v, %v", added, err)
	}
	unchanged, err := Update(original, Rule{Name: "same", Value: "old"})
	if err != nil || unchanged.Changed || unchanged.Changes != (Changes{Unchanged: 2}) {
		t.Fatalf("same update = %+v, %v", unchanged, err)
	}
	updated, err := Update(original, Rule{Name: "same", Value: "new"})
	if err != nil || !updated.Changed || updated.Changes != (Changes{Updated: 1, Unchanged: 1}) {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	removed, err := Remove(original, "same")
	if err != nil || !removed.Changed || removed.Changes != (Changes{Removed: 1, Unchanged: 1}) {
		t.Fatalf("remove = %+v, %v", removed, err)
	}
	cleared, err := Clear(mustSet(t, nil))
	if err != nil || cleared.Changed {
		t.Fatalf("clear empty = %+v, %v", cleared, err)
	}
	cleared, err = Clear(original)
	if err != nil || !cleared.Changed || cleared.Changes != (Changes{Removed: 2}) {
		t.Fatalf("clear = %+v, %v", cleared, err)
	}
	reset, err := Reset(original, original)
	if err != nil || reset.Changed || reset.Changes != (Changes{Unchanged: 2}) {
		t.Fatalf("reset same = %+v, %v", reset, err)
	}
	reset, err = Reset(added.Set, original)
	if err != nil || !reset.Changed || reset.Changes != (Changes{Removed: 1, Unchanged: 2}) {
		t.Fatalf("reset = %+v, %v", reset, err)
	}
}

// TestMutationPreconditions 固定 add/update/remove 的显式失败语义。
func TestMutationPreconditions(t *testing.T) {
	current := mustSet(t, []Rule{{Name: "present", Value: "value"}})
	if _, err := Add(current, Rule{Name: "present", Value: "another"}); err == nil {
		t.Fatal("duplicate add accepted")
	} else if stable := stableError(t, err); stable.Code != CodeAlreadyExists ||
		stable.Category != protocol.CategoryOperational || stable.Details["name"] != "present" {
		t.Fatalf("duplicate add error = %+v", stable)
	}
	if _, err := Update(current, Rule{Name: "missing", Value: "another"}); err == nil {
		t.Fatal("missing update accepted")
	} else if stable := stableError(t, err); stable.Code != CodeNotFound ||
		stable.Category != protocol.CategoryOperational {
		t.Fatalf("missing update error = %+v", stable)
	}
	if _, err := Remove(current, "missing"); err == nil {
		t.Fatal("missing remove accepted")
	} else if stable := stableError(t, err); stable.Code != CodeNotFound {
		t.Fatalf("missing remove error = %+v", stable)
	}
	if _, err := Apply(current, mustSet(t, nil), "append"); err == nil {
		t.Fatal("unknown apply mode accepted")
	}
}

// TestDomainLimitsAreEnforcedBeforeReturningCanonicalState 校验四项 Rules 上限在返回 canonical 状态前生效。
func TestDomainLimitsAreEnforcedBeforeReturningCanonicalState(t *testing.T) {
	limits := config.DefaultLimits()

	_, err := NewSet([]Rule{{Name: "large", Value: strings.Repeat("x", limits.Rules.ValueBytes+1)}})
	expectLimit(t, err, "valueBytes", limits.Rules.ValueBytes)

	many := make([]Rule, 0, limits.Rules.RulesPerScope+1)
	for index := 0; index <= limits.Rules.RulesPerScope; index++ {
		many = append(many, Rule{Name: "r" + strconv.Itoa(index), Value: "value"})
	}
	_, err = NewSet(many)
	expectLimit(t, err, "rulesPerScope", limits.Rules.RulesPerScope)

	// 256 条各 4KiB 的 value 自身都不超限，但 canonical 集合超过 1MiB。
	large := make([]Rule, 0, 256)
	for index := 0; index < 256; index++ {
		large = append(large, Rule{Name: "r" + strconv.Itoa(index), Value: strings.Repeat("x", 4096)})
	}
	_, err = NewSet(large)
	expectLimit(t, err, "ruleSetBytes", limits.Rules.RuleSetBytes)

	custom := config.DefaultLimits()
	custom.Rules.ValueBytes = 8
	custom.Rules.RuleSetBytes = 1024
	_, err = NewSet([]Rule{{Name: "a", Value: strings.Repeat("x", 9)}}, custom)
	expectLimit(t, err, "valueBytes", 8)
}

// TestDefaultLimitsApplyWithoutInjection 覆盖生产默认值装配：调用方不传 limits 时仍必须限流。
func TestDefaultLimitsApplyWithoutInjection(t *testing.T) {
	many := make([]Rule, 0, 257)
	for index := 0; index < 257; index++ {
		many = append(many, Rule{Name: "r" + strconv.Itoa(index), Value: "value"})
	}
	_, err := NewSet(many)
	expectLimit(t, err, "rulesPerScope", config.DefaultLimits().Rules.RulesPerScope)
}

// TestCanonicalizeDoesNotApplyCurrentLimits 记录历史 revision 不受后来收紧配置影响。
func TestCanonicalizeDoesNotApplyCurrentLimits(t *testing.T) {
	set := mustSet(t, []Rule{{Name: "rule", Value: strings.Repeat("x", 4096)}})
	canonical, err := Canonicalize(set)
	if err != nil {
		t.Fatalf("Canonicalize(): %v", err)
	}
	if !reflect.DeepEqual(canonical, set) {
		t.Fatalf("canonical = %+v", canonical)
	}
}

// mustSet 用生产默认 limits 建立 canonical RuleSet。
func mustSet(t *testing.T, source []Rule) Set {
	t.Helper()
	set, err := NewSet(source)
	if err != nil {
		t.Fatalf("NewSet(): %v", err)
	}
	return set
}

// expectLimit 断言容量超限错误的 limit 与 maximum 细节。
func expectLimit(t *testing.T, err error, limit string, maximum int) {
	t.Helper()
	if err == nil {
		t.Fatalf("limit %s not enforced", limit)
	}
	stable := stableError(t, err)
	if stable.Code != CodeLimitExceeded || stable.Category != protocol.CategoryUsage ||
		stable.Details["limit"] != limit || stable.Details["maximum"] != maximum {
		t.Fatalf("limit error = %+v", stable)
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
