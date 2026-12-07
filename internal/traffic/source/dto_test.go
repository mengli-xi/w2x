package source

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestSourceJSONShape 覆盖 source DTO 的对外形状。
//
// 形状是 COMMANDS §4 的合同：kind 固定 whistle-cache，coverage 固定三段，历史查询不带
// observationId。用序列化结果断言，避免字段标签漂移后命令层悄悄改了输出。
func TestSourceJSONShape(t *testing.T) {
	source := buildSource(Run{SessionID: fixtureSessionID, Incarnation: fixtureIncarnation},
		"2026-11-04T00:00:00.000Z", "2026-11-04T00:00:01.000Z",
		buildCoverage(coverageInput{cursorMissing: true}))
	encoded, err := json.Marshal(source)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	expected := `{"kind":"whistle-cache","sessionId":"` + fixtureSessionID +
		`","sourceEpoch":"` + fixtureIncarnation +
		`","readStartedAt":"2026-11-04T00:00:00.000Z","readEndedAt":"2026-11-04T00:00:01.000Z",` +
		`"coverage":{"scope":"retained-cache","continuity":"known-gap",` +
		`"reasonCodes":["no-eviction-ledger","cursor-missing-during-scan"]}}`
	if string(encoded) != expected {
		t.Fatalf("source = %s, want %s", encoded, expected)
	}
	if strings.Contains(string(encoded), "observationId") {
		t.Fatalf("history source must not carry observationId: %s", encoded)
	}
}

// TestObservationSourceJSONShape 覆盖观察类命令的 source DTO 形状。
//
// 与历史查询的差别只有 observationId 与读取区间：观察结果必须带 observationId（COMMANDS §4），
// coverage 仍是同一份基础事实；历史查询的序列化结果不出现该字段（见上一条用例）。
func TestObservationSourceJSONShape(t *testing.T) {
	started := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	ended := started.Add(1110 * time.Millisecond)
	source := ObservationSource(Run{SessionID: fixtureSessionID, Incarnation: fixtureIncarnation},
		"44444444-4444-4444-8444-444444444444", started, ended)
	encoded, err := json.Marshal(source)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	expected := `{"kind":"whistle-cache","sessionId":"` + fixtureSessionID +
		`","sourceEpoch":"` + fixtureIncarnation +
		`","observationId":"44444444-4444-4444-8444-444444444444",` +
		`"readStartedAt":"2026-11-04T00:00:00.000Z","readEndedAt":"2026-11-04T00:00:01.110Z",` +
		`"coverage":{"scope":"retained-cache","continuity":"unknown",` +
		`"reasonCodes":["no-eviction-ledger"]}}`
	if string(encoded) != expected {
		t.Fatalf("source = %s, want %s", encoded, expected)
	}
}
