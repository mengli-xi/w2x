package lock

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/storage"
)

// buildOwnerDocument 生成一份字段顺序固定的 owner JSON，供 schema 测试按需改写。
func buildOwnerDocument(t *testing.T) []byte {
	t.Helper()
	value := &owner{
		SchemaVersion:  ownerSchemaVersion,
		OwnerToken:     "30000000-0000-4000-8000-000000000001",
		PID:            ownerPID,
		ProcessStartID: testToken(ownerPID),
		OperationID:    operationID1,
		Operation:      OperationSessionStop,
		Resource:       storage.SessionLockResource(testSessionA),
		AcquiredAt:     lockBaseTime.Format(ownerTimestampLayout),
	}
	data, err := value.marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return data
}

func TestParseOwnerAcceptsCanonicalSchema(t *testing.T) {
	data := buildOwnerDocument(t)
	parsed, ok := parseOwner(data)
	if !ok {
		t.Fatalf("canonical owner rejected: %s", data)
	}
	if parsed.PID != ownerPID || parsed.Operation != OperationSessionStop || !parsed.Resource.Equal(storage.SessionLockResource(testSessionA)) {
		t.Fatalf("parsed = %+v", parsed)
	}
	if !strings.HasSuffix(string(data), "}\n") {
		t.Fatalf("owner document must end with a single newline: %q", data)
	}
	// 字段顺序也是 wire schema 的一部分：ownerToken 必须紧跟 schemaVersion。
	order := strings.Index(string(data), `"schemaVersion":1,"ownerToken"`)
	if order != 1 {
		t.Fatalf("unexpected field order: %s", data)
	}
}

func TestParseOwnerRejectsNonCanonicalSchemas(t *testing.T) {
	base := buildOwnerDocument(t)
	var decoded map[string]any
	if err := json.Unmarshal(base, &decoded); err != nil {
		t.Fatalf("unmarshal base: %v", err)
	}
	mutate := func(change func(map[string]any)) []byte {
		copied := make(map[string]any, len(decoded))
		for key, value := range decoded {
			copied[key] = value
		}
		change(copied)
		data, err := json.Marshal(copied)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return append(data, '\n')
	}
	tests := []struct {
		name string
		doc  []byte
	}{
		{"unknown field", mutate(func(doc map[string]any) { doc["extra"] = true })},
		{"unknown schema version", mutate(func(doc map[string]any) { doc["schemaVersion"] = 2 })},
		{"missing schema version", mutate(func(doc map[string]any) { delete(doc, "schemaVersion") })},
		{"unknown operation", mutate(func(doc map[string]any) { doc["operation"] = "session.start.extra" })},
		{"leaf operation", mutate(func(doc map[string]any) { doc["operation"] = "record.start" })},
		{"zero pid", mutate(func(doc map[string]any) { doc["pid"] = 0 })},
		{"negative pid", mutate(func(doc map[string]any) { doc["pid"] = -1 })},
		{"pid as float", mutate(func(doc map[string]any) { doc["pid"] = 1.5 })},
		{"invalid owner token", mutate(func(doc map[string]any) { doc["ownerToken"] = "not-a-uuid" })},
		{"invalid operation id", mutate(func(doc map[string]any) { doc["operationId"] = "not-a-uuid" })},
		{"token with whitespace", mutate(func(doc map[string]any) { doc["processStartId"] = "linux-proc-v1:x y" })},
		{"token too long", mutate(func(doc map[string]any) {
			doc["processStartId"] = "linux-proc-v1:" + strings.Repeat("a", 260)
		})},
		{"non canonical timestamp", mutate(func(doc map[string]any) { doc["acquiredAt"] = "2026-07-11T00:00:00Z" })},
		{"timestamp with offset", mutate(func(doc map[string]any) { doc["acquiredAt"] = "2026-07-11T00:00:00.000+08:00" })},
		{"resource mismatch kind", mutate(func(doc map[string]any) {
			doc["resource"] = map[string]any{"kind": "attachments", "sessionId": testSessionA}
		})},
		{"duplicate key", []byte(`{"schemaVersion":1,"schemaVersion":1}` + "\n")},
		{"trailing content", append(append([]byte{}, base...), []byte("{}")...)},
		{"empty", []byte{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, ok := parseOwner(test.doc); ok {
				t.Fatalf("accepted non-canonical owner: %s", test.doc)
			}
		})
	}
}

func TestOwnerEqual(t *testing.T) {
	value := &owner{
		SchemaVersion:  ownerSchemaVersion,
		OwnerToken:     "30000000-0000-4000-8000-000000000001",
		PID:            ownerPID,
		ProcessStartID: testToken(ownerPID),
		OperationID:    operationID1,
		Operation:      OperationSessionStop,
		Resource:       storage.SessionLockResource(testSessionA),
		AcquiredAt:     lockBaseTime.Format(ownerTimestampLayout),
	}
	other := *value
	if !value.equal(&other) {
		t.Fatal("identical owners differ")
	}
	other.OwnerToken = "30000000-0000-4000-8000-000000000002"
	if value.equal(&other) {
		t.Fatal("different owner tokens compare equal")
	}
	if value.equal(nil) {
		t.Fatal("nil owner compares equal")
	}
}

func TestIsCanonicalTimestamp(t *testing.T) {
	if !isCanonicalTimestamp(lockBaseTime.Format(ownerTimestampLayout)) {
		t.Fatal("canonical timestamp rejected")
	}
	for _, value := range []string{
		"2026-07-11T00:00:00Z",
		"2026-07-11T00:00:00.000z",
		"2026-07-11T00:00:00.0000Z",
		"2026-07-11 00:00:00.000Z",
		"",
	} {
		if isCanonicalTimestamp(value) {
			t.Fatalf("accepted non-canonical timestamp %q", value)
		}
	}
}

func TestOwnerTimestampUsesClock(t *testing.T) {
	paths := testPaths(t)
	clockTime := time.Date(2030, 1, 2, 3, 4, 5, 600*1e6, time.UTC)
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}),
		func(config *Options) { config.Clock = fixedClock{now: clockTime} })
	handle, err := locker.Acquire(storage.AttachmentsLockResource(), OperationAttachmentReconcile, operationID1)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	data := readFileOrFail(t, filepath.Join(handle.LockPath(), storage.LockOwnerFileName()))
	parsed, ok := parseOwner(data)
	if !ok || parsed.AcquiredAt != "2030-01-02T03:04:05.600Z" {
		t.Fatalf("acquiredAt = %q (ok=%v)", parsed.AcquiredAt, ok)
	}
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
}
