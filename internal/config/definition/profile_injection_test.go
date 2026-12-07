package definition

import (
	"context"
	"testing"

	"w2x/internal/config/origin"
	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/storage/lock"
)

func TestInjectedRulesOutputAndSaveExcludeOrigin(t *testing.T) {
	h := newHarness(t, stoppedState())
	source := origin.Profile{Level: "project", Name: "default", Layer: "project-default"}
	h.withLock(lock.OperationRulesMutate, func(handle *lock.Handle) {
		rs, err := rules.NewSet([]rules.Rule{{Origin: source, Name: "project.default.r", Value: "injected", Priority: 999, Sequence: 1}, {Name: "global.user.own", Value: "own", Priority: 0, Sequence: 2}})
		if err != nil {
			t.Fatal(err)
		}
		meta := store.RevisionMeta{Operation: store.OperationAdd, OperationID: testOperationID, CreatedAt: "2026-01-01T00:00:00.000Z"}
		if _, err := h.store.AppendSessionRules(testSessionID, rs, meta, handle); err != nil {
			t.Fatal(err)
		}
		vs, err := values.NewSet([]values.Source{{Origin: source, Name: "injected", Value: "i", UpdatedAt: meta.CreatedAt}, {Name: "own", Value: "o", UpdatedAt: meta.CreatedAt}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.AppendSessionValues(testSessionID, vs, meta, handle); err != nil {
			t.Fatal(err)
		}
	})
	ctx := context.Background()
	listed, _, err := h.useCase.ListRules(ctx, ListRulesInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Name != "global.user.own" || listed[1].Layer != rules.LayerProjectDefault || listed[1].Profile != "project/default" {
		t.Fatalf("list %+v", listed)
	}
	shown, _, err := h.useCase.ShowRule(ctx, ShowRuleInput{Name: "project.default.r"})
	if err != nil || shown.Profile != "project/default" {
		t.Fatalf("show %+v %v", shown, err)
	}
	if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "project.default.r", Rule: "edited"}); err != nil {
		t.Fatal(err)
	}
	v := "edited"
	if _, _, err := h.useCase.UpdateValue(ctx, UpdateValueInput{Name: "injected", Content: ValueInput{Value: &v}}); err != nil {
		t.Fatal(err)
	}
	exported, _, err := h.useCase.ExportSessionProfile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(exported.Rules) != 1 || exported.Rules[0].Name != "global.user.own" || len(exported.Values) != 1 || exported.Values["own"] != "o" {
		t.Fatalf("exported injected item %+v", exported)
	}
	if _, _, err := h.useCase.ClearRules(ctx, ClearRulesInput{}); err != nil {
		t.Fatal(err)
	}
	current, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil || len(current.Desired.Rules.Rules) != 1 || len(current.Desired.Values.Values) != 2 {
		t.Fatalf("clear did not preserve injected rules/values %+v %v", current, err)
	}

	clearAgain, _, err := h.useCase.ClearRules(ctx, ClearRulesInput{})
	if err != nil {
		t.Fatal(err)
	}
	if clearAgain.Changed || clearAgain.RuleCount != 1 || clearAgain.Revision != current.Desired.RulesRevision {
		t.Fatalf("repeat clear %+v", clearAgain)
	}
	h.files.files["own.json"] = `{"own":"replacement"}`
	applied, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "own.json"})
	if err != nil {
		t.Fatal(err)
	}
	if !applied.Changed || applied.RuleCount != 2 {
		t.Fatalf("apply %+v", applied)
	}
	repeated, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "own.json"})
	if err != nil || repeated.Changed || repeated.Revision != applied.Revision {
		t.Fatalf("repeat apply %+v %v", repeated, err)
	}
	listed, _, err = h.useCase.ListRules(ctx, ListRulesInput{})
	if err != nil || len(listed) != 2 || listed[1].Profile != "project/default" {
		t.Fatalf("post-apply list %+v %v", listed, err)
	}
	h.files.files["merge.json"] = `{"project.default.r":"merged"}`
	if _, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "merge.json", Merge: true}); err != nil {
		t.Fatal(err)
	}
	shown, _, err = h.useCase.ShowRule(ctx, ShowRuleInput{Name: "project.default.r"})
	if err != nil || shown.Profile != "project/default" || shown.Value != "merged" {
		t.Fatalf("merge %+v %v", shown, err)
	}
	h.requireNoMaterialization()
}
