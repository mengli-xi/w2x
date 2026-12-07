package checkpoint4

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// templateReport 构造一份最小报告（template 形状，指标全部为 null）。
func templateReport() Report {
	started := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	return Report{
		SchemaVersion: ReportSchemaVersion,
		Kind:          ReportKind,
		Status:        StatusTemplate,
		StartedAt:     FormatTime(started),
		FinishedAt:    FormatTime(started),
		Parameters: Parameters{
			DurationSeconds:    60,
			NoiseRatePerSecond: 20,
			SampleIntervalMs:   1000,
			StatsIntervalMs:    5000,
		},
		Scenarios: []ScenarioReport{{
			ID:     ScenarioIdleBaseline,
			Title:  "idle baseline",
			Status: "skipped",
			Reason: "template only",
			Whistle: ProcessCost{
				PID:  0,
				Note: "not measured",
			},
		}},
		Invariants:  []Invariant{ResourceBaselineInvariant()},
		Limitations: []string{"template"},
	}
}

// TestReportJSONShape 覆盖报告 JSON 的稳定形状与 null 语义。
//
// template 模式不产生任何数字；不存在的测量必须是 null，不能被序列化成 0。
func TestReportJSONShape(t *testing.T) {
	report := templateReport()
	data, err := MarshalReport(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{
		"schemaVersion", "kind", "status", "startedAt", "finishedAt",
		"environment", "parameters", "scenarios", "invariants", "findings", "limitations",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("report JSON is missing %q", key)
		}
	}
	if decoded["schemaVersion"].(float64) != ReportSchemaVersion {
		t.Fatalf("schemaVersion = %v", decoded["schemaVersion"])
	}
	if decoded["kind"].(string) != ReportKind || decoded["status"].(string) != StatusTemplate {
		t.Fatalf("kind/status = %v/%v", decoded["kind"], decoded["status"])
	}
	scenario := decoded["scenarios"].([]any)[0].(map[string]any)
	for _, key := range []string{
		"id", "title", "description", "expected", "status", "startedAt", "finishedAt",
		"durationMs", "requestCacheSize", "noise", "whistle", "sessionStats", "waits",
		"getData", "coverage", "loadAverage", "errors", "cleanup", "findings",
	} {
		if _, ok := scenario[key]; !ok {
			t.Fatalf("scenario JSON is missing %q", key)
		}
	}
	whistle := scenario["whistle"].(map[string]any)
	if whistle["cpuPercentOneCore"] != nil || whistle["rssSampleMaxBytes"] != nil ||
		whistle["cpuCumulativeDeltaMs"] != nil {
		t.Fatalf("template metrics must be null: %v", whistle)
	}
	if scenario["waits"] == nil {
		// 空切片必须是 []，不是 null；报告消费方不该为 null 额外分支。
		t.Fatalf("waits = null, want []")
	}
	if invariants := decoded["invariants"].([]any); len(invariants) != 1 {
		t.Fatalf("invariants = %v", decoded["invariants"])
	}
}

// TestWriteReportIsAtomicAndReadable 覆盖报告写入：同目录临时文件 rename，读到完整 JSON。
func TestWriteReportIsAtomicAndReadable(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "checkpoint4.json")
	if err := WriteReport(path, templateReport()); err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("report is not JSON: %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary files were left behind: %v", entries)
	}
	if entries[0].Name() != "checkpoint4.json" {
		t.Fatalf("unexpected file %q", entries[0].Name())
	}
}

// TestFormatTime 覆盖 canonical UTC 毫秒形状与零值。
func TestFormatTime(t *testing.T) {
	value := time.Date(2026, 11, 6, 10, 0, 0, 120*int(time.Millisecond), time.FixedZone("x", 8*3600))
	if got := FormatTime(value); got != "2026-11-06T02:00:00.120Z" {
		t.Fatalf("FormatTime = %q", got)
	}
	if got := FormatTime(time.Time{}); got != "" {
		t.Fatalf("zero time = %q, want empty", got)
	}
}
