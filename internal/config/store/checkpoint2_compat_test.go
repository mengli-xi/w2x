package store

import (
	"bytes"
	"os"
	"reflect"
	"strings"
	"testing"

	"w2x/internal/config/managed"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/storage"
)

// TestCheckpoint2RuleRevisionCompatibility 冻结已交付的无版本 canonical wire，
// 分别经 Session/Record 的真实 reader、渲染和下一次 mutation 证明只读内存升级。
func TestCheckpoint2RuleRevisionCompatibility(t *testing.T) {
	legacy, err := os.ReadFile("testdata/checkpoint2-rule-revision.json")
	if err != nil {
		t.Fatal(err)
	}
	// 这是升级前的完整 Record 正文，不能用新 renderer 生成期望值。
	const oldRecordBody = "# @w2x:rule name=a\n* statusCode://418\n# @w2x:end name=a\n\n# @w2x:rule name=z\nexample.test statusCode://503\n# @w2x:end name=z\n"
	for _, record := range []bool{false, true} {
		t.Run(map[bool]string{false: "session", true: "record"}[record], func(t *testing.T) {
			env := newTestEnv(t)
			env.initialize()
			scope, _ := SessionScope(env.session)
			if record {
				env.createRecord("login")
				scope, _ = RecordScope(env.session, "login")
			}
			paths, err := env.store.pathsFor(scope)
			if err != nil {
				t.Fatal(err)
			}
			revisionPath, err := paths.revisionFile(1)
			if err != nil {
				t.Fatal(err)
			}
			if err := storage.CreatePrivateFileExclusive(revisionPath, legacy); err != nil {
				t.Fatal(err)
			}
			head := `{"schemaVersion":2,"desired":{"rulesRevision":1,"valuesRevision":0},"materialized":{"rulesRevision":1,"valuesRevision":0}}`
			if record {
				head = `{"schemaVersion":2,"desired":{"rulesRevision":1,"valuesRevision":0},"activeRound":null}`
			}
			if err := storage.AtomicWritePrivateFile(paths.headFile, []byte(head)); err != nil {
				t.Fatal(err)
			}
			read := func() rules.Set {
				t.Helper()
				if record {
					current, err := env.store.ReadRecordCurrent(env.session, "login")
					if err != nil {
						t.Fatal(err)
					}
					return current.Desired.Rules
				}
				return env.current().Desired.Rules
			}
			set := read()
			want := rules.Set{LastSequence: 2, Rules: []rules.Rule{
				{Name: "a", Value: "* statusCode://418", Priority: 500, Sequence: 1},
				{Name: "z", Value: "example.test statusCode://503", Priority: 500, Sequence: 2},
			}}
			if !reflect.DeepEqual(set, want) {
				t.Fatalf("legacy = %+v", set)
			}
			body, err := managed.RenderSessionBody(set, values.Set{})
			expected := "* enable://intercept\n\n" + oldRecordBody
			if record {
				body, err = managed.RenderRecordBody(set, values.Set{}, "login")
				expected = oldRecordBody
			}
			if err != nil || body != expected {
				t.Fatalf("body=%q err=%v", body, err)
			}
			unchanged, err := os.ReadFile(revisionPath)
			if err != nil || !bytes.Equal(unchanged, legacy) {
				t.Fatal("read rewrote immutable legacy file")
			}
			updated, err := rules.Add(set, rules.Rule{Name: "b", Value: "* statusCode://429"})
			if err != nil {
				t.Fatal(err)
			}
			meta := RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt}
			var appended AppendResult
			if record {
				appended, err = env.store.AppendRecordRules(env.session, "login", updated.Set, meta, env.handle)
			} else {
				appended, err = env.store.AppendSessionRules(env.session, updated.Set, meta, env.handle)
			}
			if err != nil || !appended.Changed || appended.Revision.RulesRevision != 2 {
				t.Fatalf("%+v %v", appended, err)
			}
			if !reflect.DeepEqual(read(), updated.Set) {
				t.Fatal("upgraded roundtrip lost metadata")
			}
			nextPath, _ := paths.revisionFile(2)
			document, err := os.ReadFile(nextPath)
			if err != nil || !strings.Contains(string(document), `"schemaVersion":4`) || !strings.Contains(string(document), `"lastSequence":3`) {
				t.Fatalf("%s %v", document, err)
			}
			unchanged, err = os.ReadFile(revisionPath)
			if err != nil || !bytes.Equal(unchanged, legacy) {
				t.Fatal("mutation rewrote immutable legacy file")
			}
		})
	}
}

func TestRuleRevisionPriorityStrictDecode(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	next := ruleSet(t, "a", "a")
	if _, err := env.store.AppendSessionRules(env.session, next, valueMeta(), env.handle); err != nil {
		t.Fatal(err)
	}
	document, err := os.ReadFile(env.revisionPath(1))
	if err != nil {
		t.Fatal(err)
	}
	raw := string(document)
	for _, broken := range []string{
		strings.Replace(raw, `"priority":500`, `"priority":1000`, 1),
		strings.Replace(raw, `"priority":500`, `"priority":null`, 1),
		strings.Replace(raw, `"priority":500,`, ``, 1),
		strings.Replace(raw, `"sequence":1`, `"sequence":0`, 1),
		strings.Replace(raw, `"sequence":1`, `"sequence":null`, 1),
		strings.Replace(raw, `"lastSequence":1`, `"lastSequence":0`, 1),
		strings.Replace(raw, `"lastSequence":1,`, ``, 1),
		strings.Replace(raw, `"schemaVersion":4`, `"schemaVersion":5`, 1),
		strings.Replace(raw, `"schemaVersion":4`, `"schemaVersion":null`, 1),
		strings.Replace(raw, `"priority":500`, `"priority":500,"priority":500`, 1),
		strings.Replace(raw, `"priority":500`, `"priority":500,"unknown":1`, 1),
	} {
		if broken == raw {
			t.Fatal("test replacement did not match")
		}
		if _, err := decodeRuleRevision([]byte(broken)); err == nil {
			t.Fatalf("accepted %s", broken)
		}
	}
	legacy, err := os.ReadFile("testdata/checkpoint2-rule-revision.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, addition := range []string{`"priority":500,`, `"sequence":1,`} {
		broken := strings.Replace(string(legacy), `"name":"a",`, addition+`"name":"a",`, 1)
		if _, err := decodeRuleRevision([]byte(broken)); err == nil {
			t.Fatal("accepted partial migration")
		}
	}
}

// TestMetadataOnlyRevisionAndHighWatermarkPersistence 防止 store 的旧 name/value 比较吞掉纯排序变更。
func TestMetadataOnlyRevisionAndHighWatermarkPersistence(t *testing.T) {
	for _, record := range []bool{false, true} {
		t.Run(map[bool]string{false: "session", true: "record"}[record], func(t *testing.T) {
			env := newTestEnv(t)
			env.initialize()
			if record {
				env.createRecord("login")
			}
			appendSet := func(set rules.Set) AppendResult {
				t.Helper()
				var result AppendResult
				var err error
				if record {
					result, err = env.store.AppendRecordRules(env.session, "login", set, valueMeta(), env.handle)
				} else {
					result, err = env.store.AppendSessionRules(env.session, set, valueMeta(), env.handle)
				}
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			set := ruleSet(t, "a", "a")
			appendSet(set)
			set.Rules[0].Priority = 0
			if result := appendSet(set); !result.Changed || result.Revision.RulesRevision != 2 {
				t.Fatal(result)
			}
			set.Rules[0].Sequence = 2
			set.LastSequence = 2
			if result := appendSet(set); !result.Changed || result.Revision.RulesRevision != 3 {
				t.Fatal(result)
			}
			cleared, err := rules.Clear(set)
			if err != nil {
				t.Fatal(err)
			}
			appendSet(cleared.Set)
			var loaded rules.Set
			if record {
				current, err := env.store.ReadRecordCurrent(env.session, "login")
				if err != nil {
					t.Fatal(err)
				}
				loaded = current.Desired.Rules
			} else {
				loaded = env.current().Desired.Rules
			}
			added, err := rules.Add(loaded, rules.Rule{Name: "a", Value: "a"})
			if err != nil || added.Set.Rules[0].Sequence != 3 {
				t.Fatalf("%+v %v", added, err)
			}
		})
	}
}

// TestCheckpoint2EmptyInitCompatibility 保留检查点 2 已写出的空 revision 0 形状。
func TestCheckpoint2EmptyInitCompatibility(t *testing.T) {
	const document = `{"revision":0,"rules":[],"operation":"init","operationId":"11111111-1111-4111-8111-111111111111","createdAt":"2026-01-01T00:00:00.000Z"}`
	revision, err := decodeRuleRevision([]byte(document))
	if err != nil || revision.SchemaVersion != ruleRevisionSchemaVersion || revision.LastSequence != 0 || len(revision.Rules) != 0 {
		t.Fatalf("%+v %v", revision, err)
	}
}
