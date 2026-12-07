package definition

import (
	"context"
	"reflect"
	"testing"

	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/profile"
	"w2x/internal/protocol"
	"w2x/internal/storage/lock"
)

func TestExportSessionProfileUsesWriteOrderAndSessionScopeOnly(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	high := 999
	for _, input := range []AddRuleInput{{Name: "z", Rule: "z"}, {Name: "a", Rule: "a", Priority: &high}} {
		if _, _, err := h.useCase.AddRule(ctx, input); err != nil {
			t.Fatal(err)
		}
	}

	h.withLock(lock.OperationRulesMutate, func(handle *lock.Handle) {
		current, err := h.store.ReadSessionCurrent(testSessionID)
		if err != nil {
			t.Fatal(err)
		}
		added, err := rules.Add(current.Desired.Rules, rules.Rule{Name: "global.user.named", Value: "user-owned"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.AppendSessionRules(testSessionID, added.Set, store.RevisionMeta{Operation: store.OperationAdd, OperationID: testOperationID, CreatedAt: "2026-01-01T00:00:00.000Z"}, handle); err != nil {
			t.Fatal(err)
		}
	})
	content := "session value"
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "v", Content: ValueInput{Value: &content}}); err != nil {
		t.Fatal(err)
	}
	record := "login"
	h.mustCreateRecord(record)
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "record-only", Rule: "r", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	recordValue := "record value"
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "v", Content: ValueInput{Value: &recordValue}, RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	before := h.locker.acquires
	got, _, err := h.useCase.ExportSessionProfile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := profile.Content{SchemaVersion: 1, Rules: []profile.Rule{{Name: "z", Value: "z", Priority: 500}, {Name: "a", Value: "a", Priority: 999}, {Name: "global.user.named", Value: "user-owned", Priority: 500}}, Values: map[string]string{"v": "session value"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if h.locker.acquires != before+1 {
		t.Fatal("export did not take snapshot lock")
	}
	h.requireNoMaterialization()
	// 即使已有来源字段，也不能用名字前缀误过滤 Session 自有规则。
	h.targets.resolveErr = protocol.NewError(protocol.CategoryOperational, "SESSION_NOT_FOUND", "missing", nil)
	if _, _, err := h.useCase.ExportSessionProfile(ctx); err == nil {
		t.Fatal("ignored target resolution error")
	}
}
