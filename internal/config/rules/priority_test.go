package rules

import (
	"math"
	"reflect"
	"testing"

	"w2x/internal/config"
)

// effectiveNames 只投影测试结果，不复制排序算法。
func effectiveNames(set Set) []string {
	var names []string
	for _, rule := range EffectiveRules(set, LayerSession) {
		names = append(names, rule.Name)
	}
	return names
}

func TestPriorityWriteOrderAndNoSequenceReuse(t *testing.T) {
	set := mustSet(t, nil)
	for _, entry := range []struct {
		name     string
		priority int
	}{{"z", 500}, {"a", 500}, {"low", 0}, {"high", 999}} {
		result, err := AddWithPriority(set, Rule{Name: entry.name, Value: entry.name}, entry.priority)
		if err != nil {
			t.Fatal(err)
		}
		set = result.Set
	}
	if got := effectiveNames(set); !reflect.DeepEqual(got, []string{"high", "z", "a", "low"}) {
		t.Fatal(got)
	}
	old := set
	updated, err := Update(set, Rule{Name: "z", Value: "new"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Set.Rules[3].Priority != 500 || updated.Set.Rules[3].Sequence != 1 || updated.Set.LastSequence != 4 {
		t.Fatal(updated)
	}
	priority := 999
	updated, err = UpdateWithPriority(updated.Set, Rule{Name: "a", Value: "a"}, &priority)
	if err != nil || !updated.Changed || updated.Changes.Updated != 1 {
		t.Fatalf("%+v %v", updated, err)
	}
	if got := effectiveNames(updated.Set); !reflect.DeepEqual(got, []string{"a", "high", "z", "low"}) {
		t.Fatal(got)
	}
	removed, err := Remove(updated.Set, "high")
	if err != nil {
		t.Fatal(err)
	}
	readded, err := AddWithPriority(removed.Set, Rule{Name: "high", Value: "high"}, 999)
	if err != nil || readded.Set.LastSequence != 5 {
		t.Fatalf("%+v %v", readded, err)
	}
	if got := effectiveNames(readded.Set); !reflect.DeepEqual(got, []string{"a", "high", "z", "low"}) {
		t.Fatal(got)
	}
	cleared, err := Clear(readded.Set)
	if err != nil || cleared.Set.LastSequence != 5 {
		t.Fatalf("%+v %v", cleared, err)
	}
	added, err := Add(cleared.Set, Rule{Name: "first", Value: "first"})
	if err != nil || added.Set.Rules[0].Sequence != 6 {
		t.Fatalf("%+v %v", added, err)
	}
	reset, err := Reset(added.Set, old)
	if err != nil || reset.Set.LastSequence != 6 || !reflect.DeepEqual(reset.Set.Rules, old.Rules) {
		t.Fatalf("%+v %v", reset, err)
	}
	again, err := Add(reset.Set, Rule{Name: "next", Value: "next"})
	if err != nil || again.Set.LastSequence != 7 {
		t.Fatalf("%+v %v", again, err)
	}
}

func TestApplyOrderingMergeAndEffectiveNoOp(t *testing.T) {
	current := mustSet(t, nil)
	parsed, err := ParseApplyJSON([]byte(`{"z":"z","a":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	applied, err := Apply(current, parsed, ApplyReplace)
	if err != nil {
		t.Fatal(err)
	}
	current = applied.Set
	swapped, err := ParseApplyJSON([]byte(`{"a":"a","z":"z"}`))
	if err != nil {
		t.Fatal(err)
	}
	reordered, err := Apply(current, swapped, ApplyReplace)
	if err != nil || !reordered.Changed || reordered.Changes.Updated != 2 || reordered.Set.LastSequence != 4 {
		t.Fatalf("%+v %v", reordered, err)
	}
	if got := effectiveNames(reordered.Set); !reflect.DeepEqual(got, []string{"a", "z"}) {
		t.Fatal(got)
	}
	same, err := Apply(reordered.Set, swapped, ApplyReplace)
	if err != nil || same.Changed || !reflect.DeepEqual(same.Set, reordered.Set) {
		t.Fatalf("%+v %v", same, err)
	}
	priority := 999
	promoted, err := UpdateWithPriority(reordered.Set, Rule{Name: "z", Value: "z"}, &priority)
	if err != nil {
		t.Fatal(err)
	}
	input, err := ParseApplyJSON([]byte(`{"new-z":"new-z","a":"updated","new-a":"new-a","z":"new-value"}`))
	if err != nil {
		t.Fatal(err)
	}
	merged, err := Apply(promoted.Set, input, ApplyMerge)
	if err != nil || merged.Set.LastSequence != 6 {
		t.Fatalf("%+v %v", merged, err)
	}
	if got := effectiveNames(merged.Set); !reflect.DeepEqual(got, []string{"z", "a", "new-z", "new-a"}) {
		t.Fatal(got)
	}
	if merged.Set.Rules[0].Sequence != 3 || merged.Set.Rules[0].Value != "updated" || merged.Set.Rules[3].Priority != 999 || merged.Set.Rules[3].Sequence != 4 {
		t.Fatal(merged)
	}
	// 只有 priority 不同也必须 replace；即使名字顺序没变也不能错误 no-op。
	replaced, err := Apply(promoted.Set, swapped, ApplyReplace)
	if err != nil || !replaced.Changed || replaced.Set.LastSequence != 6 {
		t.Fatalf("%+v %v", replaced, err)
	}
	// 序号存在空洞但生效结果相同，仍应 no-op。
	sparse := swapped
	sparse.Rules = append([]Rule(nil), swapped.Rules...)
	sparse.Rules[0].Sequence = 20
	sparse.Rules[1].Sequence = 30
	sparse.LastSequence = 40
	same, err = Apply(sparse, swapped, ApplyReplace)
	if err != nil || same.Changed || same.Set.LastSequence != 40 {
		t.Fatalf("%+v %v", same, err)
	}
}

func TestPriorityAndSequenceBoundaries(t *testing.T) {
	for _, value := range []int{-1, 1000} {
		if _, err := AddWithPriority(mustSet(t, nil), Rule{Name: "a", Value: "a"}, value); err == nil {
			t.Fatalf("accepted %d", value)
		}
		if _, err := UpdateWithPriority(mustSet(t, []Rule{{Name: "a", Value: "a"}}), Rule{Name: "a", Value: "a"}, &value); err == nil {
			t.Fatalf("accepted %d", value)
		}
	}
	valid := mustSet(t, []Rule{{Name: "a", Value: "a"}, {Name: "b", Value: "b"}})
	for _, mutate := range []func(*Set){
		func(s *Set) { s.Rules[0].Sequence = 0 },
		func(s *Set) { s.Rules[1].Sequence = s.Rules[0].Sequence },
		func(s *Set) { s.LastSequence = 1 },
		func(s *Set) { s.Rules[0].Priority = 1000 },
	} {
		broken := valid
		broken.Rules = append([]Rule(nil), valid.Rules...)
		mutate(&broken)
		if _, err := Canonicalize(broken); err == nil {
			t.Fatalf("accepted %+v", broken)
		}
	}
	exhausted := Set{Rules: []Rule{}, LastSequence: math.MaxUint64}
	if _, err := Add(exhausted, Rule{Name: "a", Value: "a"}); err == nil {
		t.Fatal("sequence wrapped")
	}
	input := mustSet(t, []Rule{{Name: "a", Value: "a"}})
	for _, mode := range []ApplyMode{ApplyReplace, ApplyMerge} {
		if _, err := Apply(exhausted, input, mode); err == nil {
			t.Fatal("apply sequence wrapped")
		}
	}
	// 规则格式元数据计入整集容量；mutation 不能等到 store 才发现超限。
	limits := config.DefaultLimits()
	limits.Rules.RuleSetBytes = 80
	if _, err := Add(Set{Rules: []Rule{}}, Rule{Name: "a", Value: "a"}, limits); err == nil {
		t.Fatal("full canonical size ignored")
	}
	if LayerSession.EffectivePriority(0) != 3000 || LayerSession.EffectivePriority(999) != 3999 || LayerRecord.EffectivePriority(999) != 999 {
		t.Fatal("layer range")
	}
	if !Precedes(Rule{Priority: 0, Sequence: 2}, LayerSession, Rule{Priority: 999, Sequence: 1}, LayerRecord) {
		t.Fatal("layer not included in comparison")
	}
}
