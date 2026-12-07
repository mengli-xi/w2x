package store

import (
	"os"
	"strings"
	"testing"

	"w2x/internal/config/origin"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
)

func TestWP1RuleAndWP2ValueCompatibility(t *testing.T) {
	raw, err := os.ReadFile("testdata/wp1-rule-revision.json")
	if err != nil {
		t.Fatal(err)
	}
	revision, err := decodeRuleRevision(raw)
	if err != nil {
		t.Fatal(err)
	}
	ordered := rules.EffectiveRules(rules.Set{Rules: revision.Rules, LastSequence: revision.LastSequence}, rules.LayerSession)
	if revision.SchemaVersion != 4 || ordered[0].Name != "z" || !ordered[0].Origin.IsZero() {
		t.Fatalf("migration: %+v", revision)
	}
	encoded, err := encodeRuleRevision(revision)
	if err != nil || !strings.Contains(string(encoded), `"schemaVersion":4`) {
		t.Fatalf("encode: %s %v", encoded, err)
	}
	legacy, err := os.ReadFile("testdata/wp2-value-snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := decodeValueSnapshot(legacy)
	if err != nil {
		t.Fatal(err)
	}
	set, err := snapshot.Set()
	if err != nil || snapshot.SchemaVersion != 3 || !set.Values[0].Origin.IsZero() {
		t.Fatalf("values migration: %+v %v", snapshot, err)
	}
	encoded, err = encodeValueSnapshot(snapshot)
	if err != nil || !strings.Contains(string(encoded), `"schemaVersion":3`) {
		t.Fatalf("value encode: %s %v", encoded, err)
	}
	// 老版本不能夹带新来源，不能借迁移把未知字段洗成有效的注入项。
	for _, addition := range []string{`"origin":null,`, `"origin":{"level":"global","name":"p","layer":"profile"},`} {
		if _, err := decodeRuleRevision([]byte(strings.Replace(string(raw), `"name":"a",`, addition+`"name":"a",`, 1))); err == nil {
			t.Fatal("old rule accepted origin")
		}
		if _, err := decodeValueSnapshot([]byte(strings.Replace(string(legacy), `"name":"v",`, addition+`"name":"v",`, 1))); err == nil {
			t.Fatal("old value accepted origin")
		}
	}
}

func TestProfileOriginPersistsAcrossValueMutationAndOrphanCheck(t *testing.T) {
	e := newTestEnv(t)
	source := origin.Profile{Level: "global", Name: "p", Layer: "profile"}
	vs, err := values.NewSet([]values.Source{{Name: "v", Value: "old", UpdatedAt: testCreatedAt, Origin: source}})
	if err != nil {
		t.Fatal(err)
	}
	rs, err := rules.NewSet([]rules.Rule{{Name: "global.p.r", Value: "* resBody://{v}", Priority: 0, Sequence: 1, Origin: source}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.EnsureSessionInitialized(e.session, testOperationID, testCreatedAt, e.handle, InitialContent{Rules: rs, Values: vs}); err != nil {
		t.Fatal(err)
	}
	current, err := e.store.ReadSessionCurrent(e.session)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := values.Update(current.Desired.Values, values.Source{Name: "v", Value: "new", UpdatedAt: testCreatedAt})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.AppendSessionValues(e.session, changed.Set, valueMeta(), e.handle); err != nil {
		t.Fatal(err)
	}
	current, err = e.store.ReadSessionCurrent(e.session)
	if err != nil || current.Desired.Values.Values[0].Origin != source {
		t.Fatalf("lost origin: %+v %v", current, err)
	}
	// canonical equality must include provenance, not just name/value (profile save relies on it).
	own := changed.Set
	own.Values = append([]values.Value(nil), own.Values...)
	own.Values[0].Origin = origin.Profile{}
	if sameValues(own, changed.Set) {
		t.Fatal("origin change compared equal")
	}
}

func TestProfileOriginStrictDecode(t *testing.T) {
	raw := `{"schemaVersion":4,"lastSequence":1,"revision":0,"rules":[{"origin":{"level":"global","name":"p","layer":"profile"},"name":"global.p.r","value":"x","priority":500,"sequence":1}],"operation":"init","operationId":"11111111-1111-4111-8111-111111111111","createdAt":"2026-01-01T00:00:00.000Z"}`
	if _, err := decodeRuleRevision([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	for _, replacement := range []string{`null`, `{}`, `{"level":"global","name":"p","layer":"unknown"}`, `{"level":"global","name":"p","layer":"profile","extra":1}`, `{"Level":"global","name":"p","layer":"profile"}`} {
		broken := strings.Replace(raw, `{"level":"global","name":"p","layer":"profile"}`, replacement, 1)
		if _, err := decodeRuleRevision([]byte(broken)); err == nil {
			t.Fatalf("accepted origin %s", replacement)
		}
	}
	if _, err := decodeRuleRevision([]byte(strings.Replace(raw, `"name":"global.p.r"`, `"name":"unrelated"`, 1))); err == nil {
		t.Fatal("accepted mismatching label")
	}
}
