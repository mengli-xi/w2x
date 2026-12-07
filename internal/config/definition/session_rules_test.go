package definition

import (
	"context"
	"reflect"
	"testing"

	"w2x/internal/config"
	"w2x/internal/config/origin"
	"w2x/internal/config/rules"
	"w2x/internal/protocol"
)

func TestSessionClearReplacePreserveInjectedRules(t *testing.T) {
	injected := rules.Rule{Name: "global.default.pass", Value: "cdn.test disable://intercept", Priority: 0, Sequence: 1, Origin: origin.Profile{Level: "global", Name: "default", Layer: "global-default"}}
	current, err := rules.NewSet([]rules.Rule{injected, {Name: "own", Value: "old", Priority: 999, Sequence: 2}})
	if err != nil {
		t.Fatal(err)
	}
	limits := config.DefaultLimits()
	cleared, err := clearSessionRules(current, limits)
	if err != nil {
		t.Fatal(err)
	}
	if !cleared.Changed || cleared.Changes.Removed != 1 || len(cleared.Set.Rules) != 1 || cleared.Set.Rules[0] != injected || cleared.Set.LastSequence != 2 {
		t.Fatalf("clear %+v", cleared)
	}
	again, err := clearSessionRules(cleared.Set, limits)
	if err != nil || again.Changed || !reflect.DeepEqual(again.Set, cleared.Set) {
		t.Fatalf("clear again %+v %v", again, err)
	}
	input, err := rules.ParseApplyJSON([]byte(`{"new":"new body"}`))
	if err != nil {
		t.Fatal(err)
	}
	replaced, err := applySessionRules(current, input, rules.ApplyReplace, limits)
	if err != nil {
		t.Fatal(err)
	}
	if !replaced.Changed || replaced.Changes.Removed != 1 || replaced.Changes.Added != 1 || replaced.Set.LastSequence != 3 {
		t.Fatalf("replace %+v", replaced)
	}
	for _, r := range replaced.Set.Rules {
		if r.Name == injected.Name && r != injected {
			t.Fatalf("injected changed %+v", r)
		}
	}
	same, err := applySessionRules(replaced.Set, input, rules.ApplyReplace, limits)
	if err != nil || same.Changed {
		t.Fatalf("repeat replace %+v %v", same, err)
	}
	// 保留项仍计入完整容量，失败不能发布部分替换。
	limits.Rules.RulesPerScope = 1
	if _, err := applySessionRules(cleared.Set, input, rules.ApplyReplace, limits); err == nil {
		t.Fatal("ignored aggregate rule capacity")
	}
}

func TestSessionReservedPrefixesAndInjectedMerge(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	for _, name := range []string{"global.x", "project.x"} {
		_, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: name, Rule: "x"})
		failure := protocol.FromError(err)
		if failure == nil || failure.Category != protocol.CategoryUsage || failure.Code != rules.CodeNameInvalid || failure.Details["reasonCode"] != "PROFILE_PREFIX_RESERVED" {
			t.Fatalf("prefix error %v", err)
		}
	}
	source := origin.Profile{Level: "project", Name: "p", Layer: "profile"}
	current, err := rules.NewSet([]rules.Rule{{Name: "project.p.r", Value: "old", Priority: 900, Sequence: 1, Origin: source}})
	if err != nil {
		t.Fatal(err)
	}
	input, err := rules.ParseApplyJSON([]byte(`{"project.p.r":"updated"}`))
	if err != nil {
		t.Fatal(err)
	}
	merged, err := applySessionRules(current, input, rules.ApplyMerge, domainLimits())
	if err != nil {
		t.Fatal(err)
	}
	want := current.Rules[0]
	want.Value = "updated"
	if len(merged.Set.Rules) != 1 || merged.Set.Rules[0] != want {
		t.Fatalf("merge changed metadata %+v", merged)
	}
	if _, err := applySessionRules(current, input, rules.ApplyReplace, domainLimits()); err == nil {
		t.Fatal("replace accepted injection name")
	}
	unknown, _ := rules.ParseApplyJSON([]byte(`{"project.p.absent":"x"}`))
	if _, err := applySessionRules(current, unknown, rules.ApplyMerge, domainLimits()); err == nil {
		t.Fatal("merge added reserved name")
	}
	record := "record"
	h.mustCreateRecord(record)
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "global.x", Rule: "x", RecordName: &record}); err != nil {
		t.Fatalf("Record should not reserve prefix: %v", err)
	}
	h.files.files["record.json"] = `{"project.x":"record"}`
	if _, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "record.json", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
}
