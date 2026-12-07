package definition

import (
	"context"
	"reflect"
	"testing"

	"w2x/internal/config/materialize"
	"w2x/internal/config/rules"
	"w2x/internal/protocol"
)

func TestRulePriorityScopeRoundtrip(t *testing.T) {
	for _, record := range []bool{false, true} {
		t.Run(map[bool]string{false: "session", true: "record"}[record], func(t *testing.T) {
			h := newHarness(t, stoppedState())
			ctx := context.Background()
			var scope *string
			layer := rules.LayerSession
			if record {
				name := "login"
				scope = &name
				layer = rules.LayerRecord
				h.mustCreateRecord(name)
			}
			high := 999
			for _, input := range []AddRuleInput{
				{Name: "z", Rule: "z", RecordName: scope},
				{Name: "a", Rule: "a", RecordName: scope},
				{Name: "high", Rule: "high", RecordName: scope, Priority: &high},
			} {
				if _, _, err := h.useCase.AddRule(ctx, input); err != nil {
					t.Fatal(err)
				}
			}
			items, _, err := h.useCase.ListRules(ctx, ListRulesInput{RecordName: scope})
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, item := range items {
				names = append(names, item.Name)
				if item.Layer != layer {
					t.Fatal(item)
				}
			}
			if !reflect.DeepEqual(names, []string{"high", "z", "a"}) {
				t.Fatal(names)
			}
			shown, _, err := h.useCase.ShowRule(ctx, ShowRuleInput{Name: "z", RecordName: scope})
			if err != nil || shown.Priority != 500 || shown.Layer != layer {
				t.Fatalf("%+v %v", shown, err)
			}
			updated, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "a", Rule: "a", RecordName: scope, Priority: &high})
			if err != nil || !updated.Changed || updated.Changes.Updated != 1 {
				t.Fatalf("%+v %v", updated, err)
			}
			if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "a", Rule: "new", RecordName: scope}); err != nil {
				t.Fatal(err)
			}
			shown, _, err = h.useCase.ShowRule(ctx, ShowRuleInput{Name: "a", RecordName: scope})
			if err != nil || shown.Priority != 999 {
				t.Fatalf("%+v %v", shown, err)
			}
			h.files.files["merge.json"] = `{"new-z":"new-z","a":"merged","new-a":"new-a"}`
			if _, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "merge.json", Merge: true, RecordName: scope}); err != nil {
				t.Fatal(err)
			}
			items, _, err = h.useCase.ListRules(ctx, ListRulesInput{RecordName: scope})
			if err != nil {
				t.Fatal(err)
			}
			names = nil
			for _, item := range items {
				names = append(names, item.Name)
			}
			if !reflect.DeepEqual(names, []string{"a", "high", "z", "new-z", "new-a"}) {
				t.Fatal(names)
			}
			// 非法 priority 不产生 revision 或物化，即使直接调用用例而不是 CLI。
			invalid := 1000
			if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "z", Rule: "changed", Priority: &invalid, RecordName: scope}); err == nil {
				t.Fatal("invalid priority accepted")
			}
			after, _, err := h.useCase.ListRules(ctx, ListRulesInput{RecordName: scope})
			if err != nil || !reflect.DeepEqual(after, items) {
				t.Fatalf("invalid input changed state: %+v %v", after, err)
			}
			h.requireNoMaterialization()
		})
	}
}

func TestPriorityEffectFailureKeepsDesiredAndRecovers(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "a", Rule: "a"}); err != nil {
		t.Fatal(err)
	}
	h.materializer.materializeErr = protocol.NewError(protocol.CategoryOperational, materialize.CodeEffectUnknown, "Read-back failed", nil)
	priority := 999
	if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "a", Rule: "a", Priority: &priority}); err == nil {
		t.Fatal("effect failure hidden")
	}
	current, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Desired.Rules.Rules[0].Priority != 999 || current.Head.Materialized.RulesRevision == current.Head.Desired.RulesRevision {
		t.Fatalf("pending lost: %+v", current)
	}
	h.materializer.materializeErr = nil
	retried, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "a", Rule: "a", Priority: &priority})
	if err != nil || retried.Changed {
		t.Fatalf("retry %+v %v", retried, err)
	}
	current, err = h.store.ReadSessionCurrent(testSessionID)
	if err != nil || *current.Head.Materialized != current.Head.Desired {
		t.Fatalf("not recovered: %+v %v", current, err)
	}
}

// TestResetRestoresPriorityButKeepsHighWatermark 覆盖用例层，防止 reset 绕过纯模型的序号保护。
func TestResetRestoresPriorityButKeepsHighWatermark(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	ctx := context.Background()
	record := "login"
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "base", Rule: "base", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	h.startRound(t, record)
	priority := 999
	if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "base", Rule: "base", Priority: &priority, RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "temporary", Rule: "temporary", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.useCase.RemoveRule(ctx, RemoveRuleInput{Name: "temporary", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	reset, _, err := h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: record})
	if err != nil || !reset.Changed {
		t.Fatalf("%+v %v", reset, err)
	}
	current, err := h.store.ReadRecordCurrent(testSessionID, record)
	if err != nil {
		t.Fatal(err)
	}
	set := current.Desired.Rules
	if set.LastSequence != 2 || len(set.Rules) != 1 || set.Rules[0].Priority != 500 || set.Rules[0].Sequence != 1 {
		t.Fatalf("restored %+v", set)
	}
	same, _, err := h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: record})
	if err != nil || same.Changed || same.Revision != reset.Revision {
		t.Fatalf("%+v %v", same, err)
	}
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "temporary", Rule: "temporary", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	current, err = h.store.ReadRecordCurrent(testSessionID, record)
	if err != nil || current.Desired.Rules.LastSequence != 3 {
		t.Fatalf("%+v %v", current, err)
	}
}
