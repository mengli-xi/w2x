package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// fixtureNameRecord 构造 reserved 阶段的 name 记录。
func fixtureNameRecord() NameRecord {
	return NewNameRecord(fixtureSessionName, fixtureSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})
}

// TestNameRecordConstruction 校验 reserved/active 的字段语义。
func TestNameRecordConstruction(t *testing.T) {
	record := fixtureNameRecord()
	if record.Phase != NamePhaseReserved {
		t.Fatalf("phase = %s", record.Phase)
	}
	if record.CreatedAt != fixtureNow || record.UpdatedAt != fixtureNow {
		t.Fatalf("timestamps = %s/%s", record.CreatedAt, record.UpdatedAt)
	}
	activated := record.Activated(fixtureFixedClock{now: fixtureTime.Add(1e9)})
	if activated.Phase != NamePhaseActive {
		t.Fatalf("activated phase = %s", activated.Phase)
	}
	if activated.CreatedAt != record.CreatedAt {
		t.Fatal("Activated changed createdAt")
	}
	if activated.SessionID != record.SessionID || activated.CreationOperationID != record.CreationOperationID {
		t.Fatal("Activated changed identity")
	}
	if activated.UpdatedAt <= record.UpdatedAt {
		t.Fatalf("activated updatedAt = %s", activated.UpdatedAt)
	}
}

// TestNameRecordRoundTrip 覆盖编解码往返与字段顺序。
func TestNameRecordRoundTrip(t *testing.T) {
	record := fixtureNameRecord()
	document, err := EncodeNameRecord(record)
	if err != nil {
		t.Fatalf("EncodeNameRecord: %v", err)
	}
	keys := decodeTopLevelKeys(t, document)
	want := []string{"schemaVersion", "name", "sessionId", "operationId", "phase", "createdAt", "updatedAt"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("field order = %v, want %v", keys, want)
	}
	decoded, err := DecodeNameRecord(fixtureSessionName, document)
	if err != nil {
		t.Fatalf("DecodeNameRecord: %v", err)
	}
	if decoded != record {
		t.Fatalf("decoded = %#v, want %#v", decoded, record)
	}
}

// TestNameRecordRejectsInvalidDocuments 拒绝损坏的 name 记录。
func TestNameRecordRejectsInvalidDocuments(t *testing.T) {
	valid, err := EncodeNameRecord(fixtureNameRecord())
	if err != nil {
		t.Fatalf("EncodeNameRecord: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(valid, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	mutate := func(change func(map[string]any)) []byte {
		copied := map[string]any{}
		for key, value := range decoded {
			copied[key] = value
		}
		change(copied)
		edited, err := json.Marshal(copied)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return append(edited, '\n')
	}
	cases := map[string][]byte{
		"unknown-field":    mutate(func(m map[string]any) { m["autoAttachPlan"] = map[string]any{} }),
		"missing-field":    mutate(func(m map[string]any) { delete(m, "phase") }),
		"wrong-version":    mutate(func(m map[string]any) { m["schemaVersion"] = 2 }),
		"bad-name":         mutate(func(m map[string]any) { m["name"] = "IOS-Login" }),
		"bad-phase":        mutate(func(m map[string]any) { m["phase"] = "pending" }),
		"bad-timestamp":    mutate(func(m map[string]any) { m["createdAt"] = "2026-11-20" }),
		"updated-at-first": mutate(func(m map[string]any) { m["updatedAt"] = "2026-11-20T09:00:00.000Z" }),
		"empty":            {},
		"not-object":       []byte("[]\n"),
	}
	for name, document := range cases {
		t.Run(name, func(t *testing.T) {
			requireProtocolError(t, decodeNameError(fixtureSessionName, document), CodeNameIndexCorrupt)
		})
	}

	t.Run("name-mismatch", func(t *testing.T) {
		requireProtocolError(t, decodeNameError("other-name", valid), CodeNameIndexCorrupt)
	})
	t.Run("oversize", func(t *testing.T) {
		document := make([]byte, MaxNameRecordBytes+8)
		for index := range document {
			document[index] = ' '
		}
		requireProtocolError(t, decodeNameError(fixtureSessionName, document), CodeNameIndexCorrupt)
	})
}

// decodeNameError 只做解码，便于断言错误。
func decodeNameError(name string, document []byte) error {
	_, err := DecodeNameRecord(name, document)
	return err
}

// TestRepositoryReadNameRecord 覆盖读取缺失/损坏记录。
func TestRepositoryReadNameRecord(t *testing.T) {
	paths := fixturePaths(t)
	repository := fixtureRepository(t, paths, nil)

	record, err := repository.ReadNameRecord(fixtureSessionName)
	if err != nil || record != nil {
		t.Fatalf("ReadNameRecord = (%v, %v), want (nil, nil)", record, err)
	}

	if err := repository.CreateNameRecord(fixtureNameLockHandle(), fixtureNameRecord()); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	stored, err := repository.ReadNameRecord(fixtureSessionName)
	if err != nil || stored == nil {
		t.Fatalf("ReadNameRecord: %v", err)
	}
	if *stored != fixtureNameRecord() {
		t.Fatalf("stored = %#v", stored)
	}

	// 内容被改写成另一个 name：路径与内容不一致即损坏。
	path := filepath.Join(paths.NamesRoot(), fixtureSessionName+".json")
	other := NewNameRecord("other-name", fixtureSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})
	document, err := EncodeNameRecord(other)
	if err != nil {
		t.Fatalf("EncodeNameRecord: %v", err)
	}
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}
	requireProtocolError(t, readNameError(repository, fixtureSessionName), CodeNameIndexCorrupt)
}

// readNameError 把 ReadNameRecord 的错误转成 error。
func readNameError(repository *Repository, name string) error {
	_, err := repository.ReadNameRecord(name)
	return err
}

// TestRepositoryUpdateNameRecord 覆盖 reserved → active 与不可 repoint 规则。
func TestRepositoryUpdateNameRecord(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	current, err := repository.ReadNameRecord(fixtureSessionName)
	if err != nil || current == nil {
		t.Fatalf("ReadNameRecord: %v", err)
	}
	activated := current.Activated(fixtureFixedClock{now: fixtureTime.Add(60e9)})
	if err := repository.UpdateNameRecord(fixtureNameLockHandle(), activated); err != nil {
		t.Fatalf("UpdateNameRecord: %v", err)
	}
	stored, err := repository.ReadNameRecord(fixtureSessionName)
	if err != nil || stored == nil {
		t.Fatalf("ReadNameRecord: %v", err)
	}
	if stored.Phase != NamePhaseActive {
		t.Fatalf("phase = %s", stored.Phase)
	}

	t.Run("active-repoint", func(t *testing.T) {
		repointed := *stored
		repointed.SessionID = fixtureOtherSessionID
		requireProtocolError(t, repository.UpdateNameRecord(fixtureNameLockHandle(), repointed), CodeStateConflict)
	})
	t.Run("identity-change", func(t *testing.T) {
		changed := *stored
		changed.CreationOperationID = fixtureStopOperationID
		requireProtocolError(t, repository.UpdateNameRecord(fixtureNameLockHandle(), changed), CodeStateConflict)
	})
	t.Run("created-at-change", func(t *testing.T) {
		changed := *stored
		changed.CreatedAt = fixtureLater
		requireProtocolError(t, repository.UpdateNameRecord(fixtureNameLockHandle(), changed), CodeStateConflict)
	})
	t.Run("updated-at-regress", func(t *testing.T) {
		changed := *stored
		changed.UpdatedAt = fixtureNow
		requireProtocolError(t, repository.UpdateNameRecord(fixtureNameLockHandle(), changed), CodeStateConflict)
	})
	t.Run("only-updated-at-may-change-when-active", func(t *testing.T) {
		refreshed := *stored
		refreshed.UpdatedAt = FormatTimestamp(fixtureTime.Add(120e9))
		if err := repository.UpdateNameRecord(fixtureNameLockHandle(), refreshed); err != nil {
			t.Fatalf("UpdateNameRecord: %v", err)
		}
	})
	t.Run("missing-record", func(t *testing.T) {
		absent := NewNameRecord("other-name", fixtureOtherSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})
		handle := &lock.Handle{Resource: storage.SessionNameLockResource("other-name")}
		requireProtocolError(t, repository.UpdateNameRecord(handle, absent), CodeStateConflict)
	})
}

// TestRepositoryUpdateNameRecordRequiresState 激活时目标 state 必须存在。
func TestRepositoryUpdateNameRecordRequiresState(t *testing.T) {
	paths := fixturePaths(t)
	repository := fixtureRepository(t, paths, nil)
	if err := repository.CreateNameRecord(fixtureNameLockHandle(), fixtureNameRecord()); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	activated := fixtureNameRecord().Activated(fixtureFixedClock{now: fixtureTime.Add(60e9)})
	requireProtocolError(t, repository.UpdateNameRecord(fixtureNameLockHandle(), activated), CodeNameIndexCorrupt)
}
