package rules

import (
	"reflect"
	"strings"
	"testing"

	"w2x/internal/config"
	"w2x/internal/protocol"
)

// TestParseApplyJSONPreservesKeyOrder 校验 JSON object 的键顺序。
func TestParseApplyJSONPreservesKeyOrder(t *testing.T) {
	set, err := ParseApplyJSON([]byte(`{"z":"first\r\nsecond","a":"value"}`))
	if err != nil {
		t.Fatalf("ParseApplyJSON(): %v", err)
	}
	if want := (Set{LastSequence: 2, Rules: []Rule{
		{Name: "a", Value: "value", Priority: 500, Sequence: 2},
		{Name: "z", Value: "first\nsecond", Priority: 500, Sequence: 1},
	}}); !reflect.DeepEqual(set, want) {
		t.Fatalf("set = %+v", set)
	}

	empty, err := ParseApplyJSON([]byte(`{}`))
	if err != nil {
		t.Fatalf("empty object: %v", err)
	}
	if len(empty.Rules) != 0 {
		t.Fatalf("empty rules = %+v", empty.Rules)
	}

	// apply 解码剥离开头 BOM，字节上限仍包含 BOM。
	withBOM, err := ParseApplyJSON(append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"a":"value"}`)...))
	if err != nil {
		t.Fatalf("BOM object: %v", err)
	}
	if !reflect.DeepEqual(withBOM, (Set{LastSequence: 1, Rules: []Rule{{Name: "a", Value: "value", Priority: 500, Sequence: 1}}})) {
		t.Fatalf("BOM set = %+v", withBOM)
	}
}

// TestParseApplyJSONRejectsDuplicateKeys 不允许后一个 block 静默覆盖前一个。
func TestParseApplyJSONRejectsDuplicateKeys(t *testing.T) {
	cases := []string{
		`{"ppe":"first","ppe":"second"}`,
		`{"ppe":"first","\u0070pe":"second"}`,
	}
	for _, document := range cases {
		_, err := ParseApplyJSON([]byte(document))
		if err == nil {
			t.Fatalf("duplicate keys accepted: %s", document)
		}
		stable := stableError(t, err)
		if stable.Code != protocol.CodeArgumentInvalid || stable.Details["reason"] != ApplyReasonDuplicateKey {
			t.Fatalf("duplicate error = %+v", stable)
		}
	}
}

// TestParseApplyJSONRejectsNonObjectAndNonStringValues 覆盖严格输入形状。
func TestParseApplyJSONRejectsNonObjectAndNonStringValues(t *testing.T) {
	cases := []struct {
		document string
		reason   string
	}{
		{`[]`, ApplyReasonInvalidJSON},
		{`null`, ApplyReasonInvalidJSON},
		{`"x"`, ApplyReasonInvalidJSON},
		{`{"rule":false}`, ApplyReasonNonStringValue},
		{`{"rule":null}`, ApplyReasonNonStringValue},
		{`{"rule":1}`, ApplyReasonNonStringValue},
		{`{"rule":{"nested":"x"}}`, ApplyReasonNonStringValue},
		{`{"rule":["x"]}`, ApplyReasonNonStringValue},
		{`{"rule":"x"} {"rule":"y"}`, ApplyReasonInvalidJSON},
		{`{"rule":"x"}garbage`, ApplyReasonInvalidJSON},
		{`{"rule":}`, ApplyReasonInvalidJSON},
		{``, ApplyReasonInvalidJSON},
	}
	for _, item := range cases {
		_, err := ParseApplyJSON([]byte(item.document))
		if err == nil {
			t.Fatalf("document accepted: %s", item.document)
		}
		stable := stableError(t, err)
		if stable.Code != protocol.CodeArgumentInvalid || stable.Details["reason"] != item.reason {
			t.Fatalf("document %s error = %+v", item.document, stable)
		}
	}
}

// TestParseApplyJSONRejectsInvalidUTF8 在 JSON 解码前拒绝非法字节。
func TestParseApplyJSONRejectsInvalidUTF8(t *testing.T) {
	_, err := ParseApplyJSON([]byte{'"', 0xc3, 0x28, '"'})
	if err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
	stable := stableError(t, err)
	if stable.Details["reason"] != ApplyReasonInvalidUTF8 {
		t.Fatalf("error = %+v", stable)
	}
}

// TestParseApplyJSONValidatesNamesAndValues 保证整批输入在任何外部 effect 前完成校验。
func TestParseApplyJSONValidatesNamesAndValues(t *testing.T) {
	_, err := ParseApplyJSON([]byte(`{"Uppercase":"value"}`))
	if err == nil {
		t.Fatal("invalid name accepted")
	} else if stable := stableError(t, err); stable.Code != CodeNameInvalid {
		t.Fatalf("name error = %+v", stable)
	}

	_, err = ParseApplyJSON([]byte(`{"rule":"# @w2x:rule name=inject"}`))
	if err == nil {
		t.Fatal("managed marker accepted")
	} else if stable := stableError(t, err); stable.Code != CodeValueInvalid ||
		stable.Details["reason"] != ValueReasonManagedMarker {
		t.Fatalf("value error = %+v", stable)
	}

	// 任一输入非法时整批失败：合法条目不会留下局部结果。
	_, err = ParseApplyJSON([]byte(`{"good":"value","Uppercase":"value"}`))
	if err == nil || stableError(t, err).Code != CodeNameInvalid {
		t.Fatalf("batch with one invalid name = %v", err)
	}
}

// TestParseApplyJSONEnforcesApplyFileBytes 在解码之前拒绝超限文件。
func TestParseApplyJSONEnforcesApplyFileBytes(t *testing.T) {
	limits := config.DefaultLimits()
	document := make([]byte, limits.Rules.ApplyFileBytes+1)
	_, err := ParseApplyJSON(document)
	expectLimit(t, err, "applyFileBytes", limits.Rules.ApplyFileBytes)
}

// TestApplyEmptyInputSemantics 明确 replace/merge 对 `{}` 的不同终态。
func TestApplyEmptyInputSemantics(t *testing.T) {
	current := mustSet(t, []Rule{{Name: "base", Value: "base rule"}})
	empty := mustSet(t, nil)

	cleared, err := Apply(current, empty, ApplyReplace)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if !cleared.Changed || len(cleared.Set.Rules) != 0 || cleared.Changes != (Changes{Removed: 1}) {
		t.Fatalf("replace empty = %+v", cleared)
	}

	kept, err := Apply(current, empty, ApplyMerge)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if kept.Changed || !reflect.DeepEqual(kept.Set, current) || kept.Changes != (Changes{Unchanged: 1}) {
		t.Fatalf("merge empty = %+v", kept)
	}
}

// TestApplyMergeIsAtomicUpsert 直接钉住“整块覆盖、保留未出现 Rule”的语义。
func TestApplyMergeIsAtomicUpsert(t *testing.T) {
	current := mustSet(t, []Rule{
		{Name: "a", Value: "old-a"},
		{Name: "b", Value: "b"},
	})
	input, err := ParseApplyJSON([]byte(`{"a":"new-a\nline2"}`))
	if err != nil {
		t.Fatalf("ParseApplyJSON(): %v", err)
	}
	merged, err := Apply(current, input, ApplyMerge)
	if err != nil {
		t.Fatalf("Apply(): %v", err)
	}
	want := mustSet(t, []Rule{
		{Name: "a", Value: "new-a\nline2"},
		{Name: "b", Value: "b"},
	})
	if !merged.Changed || !reflect.DeepEqual(merged.Set, want) ||
		merged.Changes != (Changes{Updated: 1, Unchanged: 1}) {
		t.Fatalf("merged = %+v", merged)
	}
	if strings.Contains(strings.Join(ruleValues(merged.Set), ","), "old-a") {
		t.Fatal("old block survived whole-block replacement")
	}
}

// ruleValues 返回集合中的 value，便于断言旧内容没有残留。
func ruleValues(set Set) []string {
	values := make([]string, 0, len(set.Rules))
	for _, rule := range set.Rules {
		values = append(values, rule.Value)
	}
	return values
}
