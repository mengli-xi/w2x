package rules

import (
	"testing"

	"w2x/internal/config/origin"
)

func TestInjectedRulesKeepOriginUntilReplacement(t *testing.T) {
	source := origin.Profile{Level: "global", Name: "p", Layer: "profile"}
	set, err := NewSet([]Rule{{Name: "global.p.r", Value: "old", Priority: 600, Sequence: 1, Origin: source}})
	if err != nil {
		t.Fatal(err)
	}
	priority := 999
	updated, err := UpdateWithPriority(set, Rule{Name: "global.p.r", Value: "new"}, &priority)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Set.Rules[0].Origin != source || updated.Set.Rules[0].Sequence != 1 || updated.Set.Rules[0].Layer(LayerSession).EffectivePriority(999) != 2999 {
		t.Fatal(updated)
	}
	input, err := ParseApplyJSON([]byte(`{"global.p.r":"new"}`))
	if err != nil {
		t.Fatal(err)
	}
	merged, err := Apply(updated.Set, input, ApplyMerge)
	if err != nil || merged.Set.Rules[0].Origin != source {
		t.Fatalf("merge %v %v", merged, err)
	}
	// 即使名字/正文相同，replace 也必须去掉注入来源并成为 Session 自有规则。
	replaced, err := Apply(set, input, ApplyReplace)
	if err != nil || !replaced.Changed || !replaced.Set.Rules[0].Origin.IsZero() || replaced.Set.Rules[0].Sequence <= set.LastSequence {
		t.Fatalf("replace %+v %v", replaced, err)
	}
	sameContent, err := ParseApplyJSON([]byte(`{"global.p.r":"old"}`))
	if err != nil {
		t.Fatal(err)
	}
	replaced, err = Apply(set, sameContent, ApplyReplace)
	if err != nil || !replaced.Changed || !replaced.Set.Rules[0].Origin.IsZero() {
		t.Fatalf("same-content replace %+v %v", replaced, err)
	}
	cleared, err := Clear(set)
	if err != nil || len(cleared.Set.Rules) != 0 || cleared.Set.LastSequence != 1 {
		t.Fatalf("clear %+v %v", cleared, err)
	}
	removed, err := Remove(set, "global.p.r")
	if err != nil || len(removed.Set.Rules) != 0 {
		t.Fatalf("remove %+v %v", removed, err)
	}
}
