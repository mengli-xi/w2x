package values

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"w2x/internal/config"
	"w2x/internal/protocol"
)

const (
	testNow   = "2026-07-17T00:00:00.000Z"
	testLater = "2026-07-17T00:00:01.000Z"
)

// TestNewValueNormalizesOnlyLineEndings 校验换行规范化与 canonical 元数据。
func TestNewValueNormalizesOnlyLineEndings(t *testing.T) {
	item, err := NewValue(Source{Name: "patch.json", Value: "  一\r\n二\r", UpdatedAt: testNow})
	if err != nil {
		t.Fatalf("NewValue(): %v", err)
	}
	canonical := "  一\n二\n"
	sum := sha256.Sum256([]byte(canonical))
	want := Value{
		Name:      "patch.json",
		Value:     canonical,
		Bytes:     len(canonical),
		Digest:    hex.EncodeToString(sum[:]),
		UpdatedAt: testNow,
	}
	if !reflect.DeepEqual(item, want) {
		t.Fatalf("value = %+v, want %+v", item, want)
	}
	if empty, err := NewValue(Source{Name: "empty", Value: "", UpdatedAt: testNow}); err != nil || empty.Value != "" || empty.Bytes != 0 {
		t.Fatalf("empty value = %+v, %v", empty, err)
	}
	if spaces, err := NewValue(Source{Name: "spaces", Value: " \t ", UpdatedAt: testNow}); err != nil || spaces.Value != " \t " {
		t.Fatalf("whitespace value = %+v, %v", spaces, err)
	}
}

// TestNewValuePreservesBOMIdentically 覆盖位置参数与文件字节两条输入路径。
func TestNewValuePreservesBOMIdentically(t *testing.T) {
	for _, source := range []string{"\ufeffpayload", "\ufeff", "\ufeff一\r\n二\ufeff"} {
		positional, err := NewValue(Source{Name: "payload", Value: source, UpdatedAt: testNow})
		if err != nil {
			t.Fatalf("positional %q: %v", source, err)
		}
		fromBytes, err := NewValue(Source{Name: "payload", Value: string([]byte(source)), UpdatedAt: testNow})
		if err != nil {
			t.Fatalf("bytes %q: %v", source, err)
		}
		if !reflect.DeepEqual(positional, fromBytes) {
			t.Fatalf("BOM input differs: %+v vs %+v", positional, fromBytes)
		}
		if positional.Value != strings.ReplaceAll(strings.ReplaceAll(source, "\r\n", "\n"), "\r", "\n") {
			t.Fatalf("BOM value = %q", positional.Value)
		}
		if positional.Bytes != len(positional.Value) {
			t.Fatalf("BOM bytes = %d", positional.Bytes)
		}
	}
}

// TestNewValueRejectsUnsafeInput 校验非法输入的拒绝边界。
func TestNewValueRejectsUnsafeInput(t *testing.T) {
	cases := []struct {
		name   string
		value  string
		update string
		code   string
		reason string
	}{
		{"", "", "", CodeNameInvalid, ""},
		{"w2x.identity", "value", "", CodeNameInvalid, ""},
		{"Bad:Name", "value", "", CodeNameInvalid, ""},
		{"name", "\xed\xa0\x80", "", CodeInputInvalid, InputReasonInvalidUTF8},
		{"name", "a\u0000b", "", CodeInputInvalid, InputReasonNUL},
	}
	for _, item := range cases {
		source := Source{Name: item.name, Value: item.value, UpdatedAt: item.update}
		if item.update == "" {
			source.UpdatedAt = testNow
		}
		_, err := NewValue(source)
		if err == nil {
			t.Fatalf("NewValue(%q, %q) accepted", item.name, item.value)
		}
		stable := stableError(t, err)
		if stable.Code != item.code || (item.reason != "" && stable.Details["reason"] != item.reason) {
			t.Fatalf("NewValue(%q, %q) error = %+v", item.name, item.value, stable)
		}
	}
}

// TestNewValueRequiresCanonicalTimestamp 拒绝非 `toISOString()` 形状的元数据。
func TestNewValueRequiresCanonicalTimestamp(t *testing.T) {
	for _, stamp := range []string{"", "2026-07-17T00:00:00Z", "2026-07-17T00:00:00.000+00:00", "not-a-time"} {
		if _, err := NewValue(Source{Name: "value", Value: "x", UpdatedAt: stamp}); err == nil {
			t.Fatalf("timestamp %q accepted", stamp)
		}
	}
}

// TestValueSetOperations 校验排序、add/update/remove 与 updatedAt 语义。
func TestValueSetOperations(t *testing.T) {
	initial := mustSet(t, []Source{
		{Name: "z", Value: "last", UpdatedAt: testNow},
		{Name: "a", Value: "first", UpdatedAt: testNow},
	})
	if names := valueNames(initial); !reflect.DeepEqual(names, []string{"a", "z"}) {
		t.Fatalf("names = %v", names)
	}

	added, err := Add(initial, Source{Name: "middle", Value: "m", UpdatedAt: testLater})
	if err != nil {
		t.Fatalf("Add(): %v", err)
	}
	if !added.Changed || !reflect.DeepEqual(valueNames(added.Set), []string{"a", "middle", "z"}) {
		t.Fatalf("added = %+v", added)
	}
	if _, err := Add(added.Set, Source{Name: "middle", Value: "m", UpdatedAt: testLater}); err == nil {
		t.Fatal("duplicate add accepted")
	} else if stable := stableError(t, err); stable.Code != CodeAlreadyExists ||
		stable.Category != protocol.CategoryOperational || stable.Details["name"] != "middle" {
		t.Fatalf("duplicate add error = %+v", stable)
	}

	unchanged, err := Update(initial, Source{Name: "a", Value: "first", UpdatedAt: testLater})
	if err != nil {
		t.Fatalf("same update: %v", err)
	}
	if unchanged.Changed || unchanged.Set.Values[0].UpdatedAt != testNow {
		t.Fatalf("same update = %+v", unchanged)
	}

	updated, err := Update(initial, Source{Name: "a", Value: "changed", UpdatedAt: testLater})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !updated.Changed || updated.Set.Values[0].Value != "changed" ||
		updated.Set.Values[0].UpdatedAt != testLater || updated.Set.Values[0].Digest != Digest("changed") {
		t.Fatalf("update = %+v", updated)
	}
	if _, err := Update(initial, Source{Name: "missing", Value: "x", UpdatedAt: testLater}); err == nil {
		t.Fatal("missing update accepted")
	} else if stable := stableError(t, err); stable.Code != CodeNotFound {
		t.Fatalf("missing update error = %+v", stable)
	}

	removed, err := Remove(initial, "a")
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !removed.Changed || !reflect.DeepEqual(valueNames(removed.Set), []string{"z"}) {
		t.Fatalf("removed = %+v", removed)
	}
	if _, err := Remove(removed.Set, "a"); err == nil {
		t.Fatal("missing remove accepted")
	} else if stable := stableError(t, err); stable.Code != CodeNotFound {
		t.Fatalf("missing remove error = %+v", stable)
	}
}

// TestNewSetRejectsDuplicateNames 固定重复 logical name 的失败语义。
func TestNewSetRejectsDuplicateNames(t *testing.T) {
	_, err := NewSet([]Source{
		{Name: "same", Value: "a", UpdatedAt: testNow},
		{Name: "same", Value: "b", UpdatedAt: testNow},
	})
	if err == nil {
		t.Fatal("duplicate name accepted")
	}
	if stable := stableError(t, err); stable.Code != CodeAlreadyExists {
		t.Fatalf("duplicate error = %+v", stable)
	}
}

// TestPhysicalKeysAreUnambiguous 迁移 scope-qualified key/reference 用例。
func TestPhysicalKeysAreUnambiguous(t *testing.T) {
	session := SessionScope()
	record, err := RecordScope("login")
	if err != nil {
		t.Fatalf("RecordScope(): %v", err)
	}
	sessionKey, err := session.PhysicalKey("patch.json")
	if err != nil || sessionKey != "w2x:session:patch.json" {
		t.Fatalf("session key = %q, %v", sessionKey, err)
	}
	sessionRef, err := session.Reference("patch.json")
	if err != nil || sessionRef != "{w2x:session:patch.json}" {
		t.Fatalf("session reference = %q, %v", sessionRef, err)
	}
	recordKey, err := record.PhysicalKey("patch.json")
	if err != nil || recordKey != "w2x:record:login:patch.json" {
		t.Fatalf("record key = %q, %v", recordKey, err)
	}
	recordRef, err := record.Reference("patch.json")
	if err != nil || recordRef != "{w2x:record:login:patch.json}" {
		t.Fatalf("record reference = %q, %v", recordRef, err)
	}
	if sessionKey == recordKey {
		t.Fatal("same logical name collides across scopes")
	}

	if _, err := RecordScope("Bad"); err == nil {
		t.Fatal("invalid record scope accepted")
	} else if stable := stableError(t, err); stable.Code != "RECORD_NAME_INVALID" {
		t.Fatalf("record scope error = %+v", stable)
	}
	if _, err := session.PhysicalKey("w2x.identity"); err == nil {
		t.Fatal("reserved key accepted")
	}
	if _, err := (Scope{}).PhysicalKey("value"); err == nil {
		t.Fatal("zero scope accepted")
	}
	if (Scope{}).Kind() != "" || (Scope{}).RecordName() != "" {
		t.Fatal("zero scope reports a kind")
	}
	if record.Kind() != ScopeRecord || record.RecordName() != "login" ||
		session.Kind() != ScopeSession || session.RecordName() != "" {
		t.Fatalf("scope identity = %+v / %+v", session, record)
	}
}

// TestValueLimits 校验三项 Values 上限。
func TestValueLimits(t *testing.T) {
	valueLimited := limits(1024, 64, 64*1024)
	if _, err := NewValue(Source{Name: "item", Value: strings.Repeat("x", 1024), UpdatedAt: testNow}, valueLimited); err != nil {
		t.Fatalf("limit boundary rejected: %v", err)
	}
	_, err := NewValue(Source{Name: "item", Value: strings.Repeat("x", 1025), UpdatedAt: testNow}, valueLimited)
	expectValueLimit(t, err, "valueBytes", 1024)

	countLimited := limits(1024, 1, 64*1024)
	_, err = NewSet([]Source{
		{Name: "a", Value: "", UpdatedAt: testNow},
		{Name: "b", Value: "", UpdatedAt: testNow},
	}, countLimited)
	expectValueLimit(t, err, "valuesPerScope", 1)

	setLimited := limits(64*1024, 64, 64*1024)
	_, err = NewSet([]Source{{Name: "item", Value: strings.Repeat("x", 64*1024), UpdatedAt: testNow}}, setLimited)
	expectValueLimit(t, err, "valueSetBytes", 64*1024)
}

// TestDefaultValueLimitsApplyWithoutInjection 覆盖生产默认值装配。
func TestDefaultValueLimitsApplyWithoutInjection(t *testing.T) {
	limits := config.DefaultLimits()
	_, err := NewValue(Source{Name: "large", Value: strings.Repeat("x", limits.Values.ValueBytes+1), UpdatedAt: testNow})
	expectValueLimit(t, err, "valueBytes", limits.Values.ValueBytes)

	many := make([]Source, 0, limits.Values.ValuesPerScope+1)
	for index := 0; index <= limits.Values.ValuesPerScope; index++ {
		many = append(many, Source{Name: "v" + strconv.Itoa(index), Value: "", UpdatedAt: testNow})
	}
	_, err = NewSet(many)
	expectValueLimit(t, err, "valuesPerScope", limits.Values.ValuesPerScope)

	large := make([]Source, 0, 64)
	for index := 0; index < 64; index++ {
		large = append(large, Source{Name: "v" + strconv.Itoa(index), Value: strings.Repeat("x", 20*1024), UpdatedAt: testNow})
	}
	_, err = NewSet(large)
	expectValueLimit(t, err, "valueSetBytes", limits.Values.ValueSetBytes)
}

// TestCanonicalizeRejectsInconsistentMetadata 保证 bytes/digest/顺序不是第二权威可以随意伪造。
func TestCanonicalizeRejectsInconsistentMetadata(t *testing.T) {
	canonical := mustSet(t, []Source{
		{Name: "a", Value: "a", UpdatedAt: testNow},
		{Name: "b", Value: "b", UpdatedAt: testNow},
	})
	if got, err := Canonicalize(canonical); err != nil || !reflect.DeepEqual(got, canonical) {
		t.Fatalf("Canonicalize() = %+v, %v", got, err)
	}

	mutations := []func(*Set){
		func(set *Set) { set.Values[0], set.Values[1] = set.Values[1], set.Values[0] },
		func(set *Set) { set.Values[0].Digest = Digest("other") },
		func(set *Set) { set.Values[0].Bytes++ },
		func(set *Set) { set.Values[0].UpdatedAt = "not-a-time" },
		func(set *Set) { set.Values[0].Value = "a\r\nb" },
		func(set *Set) { set.Values[0].Name = "Bad" },
	}
	for index, mutate := range mutations {
		broken := Set{Values: append([]Value(nil), canonical.Values...)}
		mutate(&broken)
		if _, err := Canonicalize(broken); err == nil {
			t.Fatalf("mutation %d accepted", index)
		}
	}
}

// TestNewSetIsDeterministic 保证同一输入多批次结果逐字节相同。
func TestNewSetIsDeterministic(t *testing.T) {
	left := mustSet(t, []Source{
		{Name: "z", Value: "z", UpdatedAt: testNow},
		{Name: "a", Value: "a", UpdatedAt: testNow},
	})
	right := mustSet(t, []Source{
		{Name: "a", Value: "a", UpdatedAt: testNow},
		{Name: "z", Value: "z", UpdatedAt: testNow},
	})
	if !reflect.DeepEqual(left, right) {
		t.Fatalf("different input order produced different sets: %+v vs %+v", left, right)
	}
}

// mustSet 用生产默认 limits 建立 canonical ValueSet。
func mustSet(t *testing.T, source []Source) Set {
	t.Helper()
	set, err := NewSet(source)
	if err != nil {
		t.Fatalf("NewSet(): %v", err)
	}
	return set
}

// valueNames 返回集合中的 logical name。
func valueNames(set Set) []string {
	names := make([]string, 0, len(set.Values))
	for _, item := range set.Values {
		names = append(names, item.Name)
	}
	return names
}

// limits 构造只改 Values 部分的测试配置。
func limits(valueBytes, valuesPerScope, valueSetBytes int) config.Limits {
	configured := config.DefaultLimits()
	configured.Values = config.ValueLimits{
		ValueBytes:     valueBytes,
		ValuesPerScope: valuesPerScope,
		ValueSetBytes:  valueSetBytes,
	}
	return configured
}

// expectValueLimit 断言 Values 容量错误的 limit 与 maximum 细节。
func expectValueLimit(t *testing.T, err error, limit string, maximum int) {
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
