package definition

import (
	"context"
	"strings"
	"testing"

	"w2x/internal/config/values"
	"w2x/internal/protocol"
)

// value 把字符串投影成 positional 输入。
func value(content string) ValueInput { return ValueInput{Value: &content} }

// TestValuesLifecycleOnSessionScope 覆盖 add/list/show/update/remove 与 reference。
func TestValuesLifecycleOnSessionScope(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	added, warnings, err := h.useCase.AddValue(ctx, AddValueInput{Name: "experiment.json",
		Content: value(`{"enable":false}`)})
	if err != nil {
		t.Fatalf("AddValue: %v", err)
	}
	if !added.Changed || added.Revision != 1 || added.ValueCount != 1 || added.Scope != "session" ||
		added.Reference != "{w2x:session:experiment.json}" || added.Bytes != len(`{"enable":false}`) ||
		len(added.Digest) != 64 {
		t.Fatalf("added = %+v", added)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %+v", warnings)
	}
	// 相同内容 update 不推进 revision、不重写 Whistle。
	before := len(h.materializer.calls)
	updated, _, err := h.useCase.UpdateValue(ctx, UpdateValueInput{Name: "experiment.json",
		Content: value(`{"enable":false}`)})
	if err != nil {
		t.Fatalf("UpdateValue: %v", err)
	}
	if updated.Changed || updated.Revision != 1 || updated.UpdatedAt != added.UpdatedAt {
		t.Fatalf("updated = %+v", updated)
	}
	if len(h.materializer.calls) != before+1 {
		t.Fatalf("no-op update calls = %v", h.materializer.calls[before:])
	}
	items, warnings, err := h.useCase.ListValues(ctx, ListValuesInput{})
	if err != nil {
		t.Fatalf("ListValues: %v", err)
	}
	if len(items) != 1 || items[0].Name != "experiment.json" || items[0].Revision != 1 ||
		items[0].Reference != "{w2x:session:experiment.json}" || len(warnings) != 0 {
		t.Fatalf("items = %+v warnings = %+v", items, warnings)
	}
	shown, _, err := h.useCase.ShowValue(ctx, ShowValueInput{Name: "experiment.json"})
	if err != nil {
		t.Fatalf("ShowValue: %v", err)
	}
	if shown.Value != `{"enable":false}` || shown.Digest != added.Digest {
		t.Fatalf("shown = %+v", shown)
	}
	removed, _, err := h.useCase.RemoveValue(ctx, RemoveValueInput{Name: "experiment.json"})
	if err != nil {
		t.Fatalf("RemoveValue: %v", err)
	}
	if !removed.Changed || removed.Revision != 2 || removed.ValueCount != 0 || removed.Bytes != 0 ||
		removed.Digest != "" || removed.UpdatedAt != "" {
		t.Fatalf("removed = %+v", removed)
	}
	if _, _, err := h.useCase.ShowValue(ctx, ShowValueInput{Name: "experiment.json"}); err == nil {
		t.Fatal("removed value is still readable")
	} else {
		assertCode(t, err, values.CodeNotFound)
	}
}

// TestValuesInputSourceSelection 覆盖 positional/--file 二选一与内容校验。
func TestValuesInputSourceSelection(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags"}); err == nil {
		t.Fatal("missing Value input was accepted")
	} else {
		assertCode(t, err, protocol.CodeArgumentInvalid)
		assertDetail(t, err, "argument", "value|file")
	}
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags", Content: ValueInput{
		Value: stringPtr("x"), File: stringPtr("payload"),
	}}); err == nil {
		t.Fatal("two Value inputs were accepted")
	} else {
		assertCode(t, err, protocol.CodeArgumentInvalid)
	}
	// --file 读取失败沿用 CLI_ARGUMENT_INVALID，并以 argument=file 区分。
	file := "missing-file"
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags",
		Content: ValueInput{File: &file}}); err == nil {
		t.Fatal("unreadable file was accepted")
	} else {
		assertCode(t, err, protocol.CodeArgumentInvalid)
		assertDetail(t, err, "argument", "file")
	}
	h.files.files["invalid"] = string([]byte{0xc3, 0x28})
	file = "invalid"
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags",
		Content: ValueInput{File: &file}}); err == nil {
		t.Fatal("invalid UTF-8 was accepted")
	} else {
		assertCode(t, err, values.CodeInputInvalid)
	}
	h.files.files["nul"] = "a\x00b"
	file = "nul"
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags",
		Content: ValueInput{File: &file}}); err == nil {
		t.Fatal("NUL content was accepted")
	} else {
		assertCode(t, err, values.CodeInputInvalid)
	}
	// 空 Value 与 whitespace-only 都合法，CRLF 折成 LF。
	h.files.files["crlf"] = "line1\r\nline2\r"
	file = "crlf"
	added, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags", Content: ValueInput{File: &file}})
	if err != nil {
		t.Fatalf("AddValue: %v", err)
	}
	if !added.Changed {
		t.Fatalf("added = %+v", added)
	}
	shown, _, err := h.useCase.ShowValue(ctx, ShowValueInput{Name: "flags"})
	if err != nil {
		t.Fatalf("ShowValue: %v", err)
	}
	if shown.Value != "line1\nline2\n" {
		t.Fatalf("value = %q", shown.Value)
	}
	empty, _, err := h.useCase.UpdateValue(ctx, UpdateValueInput{Name: "flags", Content: value("")})
	if err != nil {
		t.Fatalf("empty update: %v", err)
	}
	if !empty.Changed || empty.Bytes != 0 {
		t.Fatalf("empty = %+v", empty)
	}
}

// TestValuesIsolateSessionAndIdleRecordScopes 覆盖同名 Value 在两种 scope 的隔离。
func TestValuesIsolateSessionAndIdleRecordScopes(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	h.mustCreateRecord("login")
	record := "login"
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags", Content: value("session")}); err != nil {
		t.Fatalf("session AddValue: %v", err)
	}
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags", Content: value("record"),
		RecordName: &record}); err != nil {
		t.Fatalf("record AddValue: %v", err)
	}
	sessionScope, _, err := h.useCase.ShowValue(ctx, ShowValueInput{Name: "flags"})
	if err != nil {
		t.Fatalf("ShowValue session: %v", err)
	}
	recordScope, _, err := h.useCase.ShowValue(ctx, ShowValueInput{Name: "flags", RecordName: &record})
	if err != nil {
		t.Fatalf("ShowValue record: %v", err)
	}
	if sessionScope.Value != "session" || sessionScope.Reference != "{w2x:session:flags}" {
		t.Fatalf("session = %+v", sessionScope)
	}
	if recordScope.Value != "record" || recordScope.Reference != "{w2x:record:login:flags}" {
		t.Fatalf("record = %+v", recordScope)
	}
	// 只有 Session scope 的变更会触发物化。
	if got := h.countCalls("materialize"); got != 1 {
		t.Fatalf("materialize calls = %d, want exactly the Session mutation", got)
	}
}

// TestValuesStoppedSessionStaysLocal 覆盖 stopped Session 的离线修改。
func TestValuesStoppedSessionStaysLocal(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	added, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "offline", Content: value("local")})
	if err != nil {
		t.Fatalf("AddValue: %v", err)
	}
	if !added.Changed || added.Revision != 1 {
		t.Fatalf("added = %+v", added)
	}
	h.requireNoMaterialization()
	shown, _, err := h.useCase.ShowValue(ctx, ShowValueInput{Name: "offline"})
	if err != nil || shown.Value != "local" {
		t.Fatalf("shown = %+v, %v", shown, err)
	}
}

// TestValuesRejectMissingName 覆盖 update/remove/show 的缺失目标。
func TestValuesRejectMissingName(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	for _, run := range []func() error{
		func() error {
			_, _, err := h.useCase.UpdateValue(ctx, UpdateValueInput{Name: "absent", Content: value("x")})
			return err
		},
		func() error {
			_, _, err := h.useCase.RemoveValue(ctx, RemoveValueInput{Name: "absent"})
			return err
		},
		func() error {
			_, _, err := h.useCase.ShowValue(ctx, ShowValueInput{Name: "absent"})
			return err
		},
	} {
		if err := run(); err == nil {
			t.Fatal("missing Value name was accepted")
		} else {
			assertCode(t, err, values.CodeNotFound)
		}
	}
	// 保留名 w2x.identity 不属于该命令面。
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "w2x.identity", Content: value("x")}); err == nil {
		t.Fatal("reserved value name was accepted")
	} else {
		assertCode(t, err, values.CodeNameInvalid)
	}
}

// TestValuesManagedFormLimitRejectsBeforeAnyEffect 覆盖 3 MiB encoded form 上限。
//
// Values 的 canonical 上限是 1 MiB，但 urlencoded form 会把每个非 ASCII 字节膨胀成 3 个字节，
// 因此“合法 canonical 内容 + 一条较大的 Rule”就可以超过 Whistle 的 3 MiB 请求上限。
func TestValuesManagedFormLimitRejectsBeforeAnyEffect(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	huge := strings.Repeat("中", 170_000)
	for _, name := range []string{"one", "two"} {
		if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: name, Content: value(huge)}); err != nil {
			t.Fatalf("AddValue %s: %v", name, err)
		}
	}
	h.materializer.calls = nil
	_, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "oversized", Rule: "# " + strings.Repeat("中", 19_999)})
	if err == nil {
		t.Fatal("oversized encoded managed list was accepted")
	}
	assertCode(t, err, values.CodeLimitExceeded)
	assertDetail(t, err, "limit", "managedListEncodedRequestBytes")
	h.requireNoMaterialization()
	current, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil {
		t.Fatalf("ReadSessionCurrent: %v", err)
	}
	if current.Head.Desired.RulesRevision != 0 {
		t.Fatalf("revision advanced despite the limit error: %+v", current.Head)
	}
}

// TestValuesFileLimitIsReported 覆盖 --file 超过单 Value 上限。
func TestValuesFileLimitIsReported(t *testing.T) {
	h := newHarness(t, stoppedState())
	h.files.files["big"] = strings.Repeat("x", 512*1024+1)
	file := "big"
	if _, _, err := h.useCase.AddValue(context.Background(), AddValueInput{Name: "big",
		Content: ValueInput{File: &file}}); err == nil {
		t.Fatal("oversized value file was accepted")
	} else {
		assertCode(t, err, values.CodeLimitExceeded)
		assertDetail(t, err, "limit", "valueBytes")
	}
}

// stringPtr 返回字符串指针。
func stringPtr(value string) *string { return &value }
