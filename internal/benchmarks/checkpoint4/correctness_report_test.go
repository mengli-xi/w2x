package checkpoint4

// 本文件覆盖采集正确性 harness 的参数默认值与报告形状（含 -plan 骨架的写出）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCorrectnessOptionsDefaults 覆盖完整/冒烟规模与非法清理规模。
func TestCorrectnessOptionsDefaults(t *testing.T) {
	full, err := (CorrectnessOptions{PlanOnly: true}).withCorrectnessDefaults()
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if full.Records != DefaultCorrectnessRecords {
		t.Fatalf("records = %d", full.Records)
	}
	if len(full.Concurrency) != 3 || full.Concurrency[0] != 1 || full.Concurrency[2] != 32 {
		t.Fatalf("concurrency = %v", full.Concurrency)
	}
	if full.CleanupRecords != DefaultCorrectnessCleanupRecords {
		t.Fatalf("cleanup records = %d", full.CleanupRecords)
	}
	if full.SearchLimit != DefaultCorrectnessSearchLimit {
		t.Fatalf("search limit = %d", full.SearchLimit)
	}
	if full.OutPath != "docs/notes/benchmarks/correctness-pending.json" {
		t.Fatalf("plan out path = %q", full.OutPath)
	}
	if full.MarkdownPath != "docs/notes/benchmarks/correctness.md" {
		t.Fatalf("plan markdown path = %q", full.MarkdownPath)
	}

	smoke, err := (CorrectnessOptions{
		Smoke: true, Binary: "/bin/true", WhistlePackage: "/tmp/whistle",
	}).withCorrectnessDefaults()
	if err != nil {
		t.Fatalf("smoke defaults: %v", err)
	}
	if smoke.Records != correctnessSmokeRecords {
		t.Fatalf("smoke records = %d", smoke.Records)
	}
	if len(smoke.Concurrency) != 2 || smoke.Concurrency[1] != 8 {
		t.Fatalf("smoke concurrency = %v", smoke.Concurrency)
	}
	if smoke.CleanupRecords != correctnessSmokeCleanupRecords {
		t.Fatalf("smoke cleanup records = %d", smoke.CleanupRecords)
	}
	if smoke.OutPath != "docs/notes/benchmarks/correctness-smoke-"+smoke.Today.UTC().Format("2006-01-02")+".json" {
		t.Fatalf("smoke out path = %q", smoke.OutPath)
	}

	if _, err := (CorrectnessOptions{PlanOnly: true, CleanupRecords: 1000}).withCorrectnessDefaults(); err == nil {
		t.Fatal("cleanup records below the 3x reqCacheSize threshold must be rejected")
	}
	if _, err := (CorrectnessOptions{PlanOnly: true, Scenarios: []string{"nope"}}).withCorrectnessDefaults(); err == nil {
		t.Fatal("unknown scenario must be rejected")
	}
	if _, err := (CorrectnessOptions{PlanOnly: true, SearchLimit: 501}).withCorrectnessDefaults(); err == nil {
		t.Fatal("search limit above 500 must be rejected")
	}
	if _, err := (CorrectnessOptions{PlanOnly: true, Concurrency: []int{0}}).withCorrectnessDefaults(); err == nil {
		t.Fatal("non-positive concurrency must be rejected")
	}
}

// TestApplyCorrectnessEnv 覆盖环境变量覆盖与错误值。
func TestApplyCorrectnessEnv(t *testing.T) {
	values := map[string]string{
		"W2X_BENCH_BINARY":                "/tmp/w2x",
		"W2X_BENCH_SMOKE":                 "1",
		"W2X_BENCH_CORR_RECORDS":          "7",
		"W2X_BENCH_CORR_CONCURRENCY":      "2, 4",
		"W2X_BENCH_CORR_CLEANUP_RECORDS":  "1800",
		"W2X_BENCH_CORR_NOISE_RATE":       "12.5",
		"W2X_BENCH_CORR_WAIT_TIMEOUT":     "9s",
		"W2X_BENCH_CORR_CLEANUP_TIMEOUT":  "30",
		"W2X_BENCH_CORR_COMMAND_TIMEOUT":  "45s",
		"W2X_BENCH_CORR_SCENARIOS_INJECT": "ignored",
	}
	lookup := func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
	options, err := ApplyCorrectnessEnv(CorrectnessOptions{}, lookup)
	if err != nil {
		t.Fatalf("ApplyCorrectnessEnv: %v", err)
	}
	if options.Records != 7 || options.CleanupRecords != 1800 || options.NoiseRate != 12.5 {
		t.Fatalf("options = %+v", options)
	}
	if len(options.Concurrency) != 2 || options.Concurrency[0] != 2 || options.Concurrency[1] != 4 {
		t.Fatalf("concurrency = %v", options.Concurrency)
	}
	if options.WaitTimeout.Seconds() != 9 || options.CleanupTimeout.Seconds() != 30 ||
		options.CommandTimeout.Seconds() != 45 {
		t.Fatalf("timeouts = %+v", options)
	}
	if !options.Smoke || options.Binary != "/tmp/w2x" {
		t.Fatalf("base env did not apply: %+v", options)
	}

	badLookup := func(key string) (string, bool) {
		if key == "W2X_BENCH_CORR_CONCURRENCY" {
			return "1,nope", true
		}
		return "", false
	}
	if _, err := ApplyCorrectnessEnv(CorrectnessOptions{}, badLookup); err == nil {
		t.Fatal("invalid concurrency env must be rejected")
	}
}

// TestCorrectnessTemplateReportShape 覆盖模板报告的形状与口径。
func TestCorrectnessTemplateReportShape(t *testing.T) {
	options, err := (CorrectnessOptions{PlanOnly: true}).withCorrectnessDefaults()
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	report := BuildCorrectnessTemplateReport(options)
	if report.Status != StatusTemplate {
		t.Fatalf("status = %q", report.Status)
	}
	if len(report.Scenarios) != len(DefaultCorrectnessScenarios()) {
		t.Fatalf("scenarios = %d", len(report.Scenarios))
	}
	for _, scenario := range report.Scenarios {
		if scenario.Status != "skipped" || scenario.Measured {
			t.Fatalf("template scenario %s = %+v", scenario.ID, scenario)
		}
		if scenario.RequestCacheSize == 0 {
			t.Fatalf("template scenario %s has no reqCacheSize", scenario.ID)
		}
	}
	if len(report.Coverage) == 0 {
		t.Fatal("coverage matrix must not be empty")
	}
	foundEnforced := false
	foundNotCovered := false
	for _, difference := range report.ExpectedDifferences {
		switch difference.Status {
		case "enforced":
			foundEnforced = true
		case "not-covered":
			foundNotCovered = true
		case "uncertain":
			t.Fatalf("zero-length shapes are now enforced, no uncertain row is expected: %+v", difference)
		}
	}
	if !foundEnforced || !foundNotCovered {
		t.Fatalf("expected difference table must contain enforced and not-covered rows: %+v",
			report.ExpectedDifferences)
	}
	if len(report.Invariants) != 1 || report.Invariants[0].Status != InvariantStatusNotRun {
		t.Fatalf("template invariants = %+v", report.Invariants)
	}
	if len(report.Parameters.CorpusShapes) == 0 || len(report.Parameters.CleanupShapes) == 0 {
		t.Fatalf("template parameters = %+v", report.Parameters)
	}

	data, err := MarshalCorrectnessReport(report)
	if err != nil {
		t.Fatalf("MarshalCorrectnessReport: %v", err)
	}
	var shape struct {
		Scenarios           []json.RawMessage `json:"scenarios"`
		Coverage            []json.RawMessage `json:"coverage"`
		ExpectedDifferences []json.RawMessage `json:"expectedDifferences"`
		OpenQuestions       []json.RawMessage `json:"openQuestions"`
		Limitations         []string          `json:"limitations"`
	}
	if err := json.Unmarshal(data, &shape); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if len(shape.OpenQuestions) != 0 || len(shape.Limitations) == 0 {
		t.Fatalf("report shape = %+v", shape)
	}
	if strings.Contains(string(data), `"scenarios": null`) {
		t.Fatal("report must normalize nil slices to empty arrays")
	}
}

// TestWriteCorrectnessPlan 覆盖 -plan 写出 JSON/Markdown 骨架。
func TestWriteCorrectnessPlan(t *testing.T) {
	directory := t.TempDir()
	options, err := (CorrectnessOptions{
		PlanOnly:     true,
		OutPath:      filepath.Join(directory, "correctness-pending.json"),
		MarkdownPath: filepath.Join(directory, "correctness.md"),
	}).withCorrectnessDefaults()
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if err := WriteCorrectnessPlan(options); err != nil {
		t.Fatalf("WriteCorrectnessPlan: %v", err)
	}
	raw, err := os.ReadFile(options.OutPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report CorrectnessReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Kind != CorrectnessReportKind || report.SchemaVersion != CorrectnessReportSchemaVersion {
		t.Fatalf("report identity = %+v", report)
	}
	markdown, err := os.ReadFile(options.MarkdownPath)
	if err != nil {
		t.Fatalf("read markdown: %v", err)
	}
	text := string(markdown)
	for _, want := range []string{
		"# 采集正确性 harness 报告",
		"## 怎么跑",
		"## 覆盖矩阵",
		"## 对账口径",
		"## 预期差异表",
		"## 结果",
		"## 待宿主机确认",
		"## 限制",
		"scripts/benchmark/correctness -smoke",
		"-out docs/notes/benchmarks/correctness-$(date +%F).json",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("markdown is missing %q", want)
		}
	}
}

// TestMarshalCorrectnessMarkdownRendersOpenQuestions 覆盖待确认小节的分支表。
func TestMarshalCorrectnessMarkdownRendersOpenQuestions(t *testing.T) {
	report := CorrectnessReport{
		Status: StatusSmoke,
		OpenQuestions: []CorrectnessOpenQuestion{{
			ID:       "uncertain-body-shape/post-empty/request.body.state",
			Question: "零长正文的形状未收敛",
			Evidence: "账本期望 empty 或 unavailable",
			Contract: "traffic-model §3.6",
			Branches: []CorrectnessOpenQuestionBranch{
				{Body: "empty", State: "complete", Completeness: "complete=true reasons=[]", Count: 3},
				{Body: "unavailable", State: "incomplete", Completeness: "complete=false reasons=[body-missing]", Count: 1},
			},
		}},
	}
	markdown := string(MarshalCorrectnessMarkdown(report))
	for _, want := range []string{
		"## 待宿主机确认",
		"### uncertain-body-shape/post-empty/request.body.state",
		"| 正文分支 | state | completeness | 次数 |",
		"| empty | complete | complete=true reasons=[] | 3 |",
		"| unavailable | incomplete | complete=false reasons=[body-missing] | 1 |",
	} {
		if !strings.Contains(markdown, want) {
			t.Fatalf("markdown is missing %q:\n%s", want, markdown)
		}
	}
}

// TestMarshalCorrectnessReportIncludesDiffContext 覆盖差异记录的时间戳与负载。
func TestMarshalCorrectnessReportIncludesDiffContext(t *testing.T) {
	load := [3]float64{1.25, 2.5, 3.75}
	report := CorrectnessReport{
		Status: StatusSmoke,
		Scenarios: []CorrectnessScenarioReport{{
			ID:     "wait-accuracy",
			Status: "failed",
			Diffs: []CorrectnessDiff{{
				Scenario: "wait-accuracy", CaseID: "run/w/0000/01", Field: "cli.detail",
				Expected: "detail 成功", Actual: "SESSION_RUNNING_UNHEALTHY",
				At: "2026-11-10T00:00:01.500Z", LoadAverage: &load,
			}},
		}},
	}
	data, err := MarshalCorrectnessReport(report)
	if err != nil {
		t.Fatalf("MarshalCorrectnessReport: %v", err)
	}
	var decoded struct {
		Scenarios []struct {
			Diffs []struct {
				At          string      `json:"at"`
				LoadAverage *[3]float64 `json:"loadAverage"`
			} `json:"diffs"`
		} `json:"scenarios"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if len(decoded.Scenarios) != 1 || len(decoded.Scenarios[0].Diffs) != 1 {
		t.Fatalf("diffs shape = %+v", decoded.Scenarios)
	}
	diff := decoded.Scenarios[0].Diffs[0]
	if diff.At != "2026-11-10T00:00:01.500Z" || diff.LoadAverage == nil ||
		diff.LoadAverage[0] != 1.25 || diff.LoadAverage[2] != 3.75 {
		t.Fatalf("diff context = %+v", diff)
	}
	markdown := string(MarshalCorrectnessMarkdown(report))
	if !strings.Contains(markdown, "| 观测时间 | load (1/5/15) |") ||
		!strings.Contains(markdown, "2026-11-10T00:00:01.500Z") ||
		!strings.Contains(markdown, "1.25 / 2.50 / 3.75") {
		t.Fatalf("markdown is missing the diff context columns:\n%s", markdown)
	}
}

// TestBuildCorrectnessOpenQuestionsGroupsBranches 覆盖不确定分支的合并计数。
func TestBuildCorrectnessOpenQuestionsGroupsBranches(t *testing.T) {
	differences := []CorrectnessExpectedDifference{
		{ID: "uncertain-body-shape", Shape: "post-empty", Field: "request.body.state",
			Observed: "empty", State: "complete", Completeness: "complete=true reasons=[]",
			Contract: "model", Uncertain: true, Expectation: "empty | unavailable"},
		{ID: "uncertain-body-shape", Shape: "post-empty", Field: "request.body.state",
			Observed: "empty", State: "complete", Completeness: "complete=true reasons=[]",
			Contract: "model", Uncertain: true, Expectation: "empty | unavailable"},
		{ID: "uncertain-body-shape", Shape: "post-empty", Field: "request.body.state",
			Observed: "unavailable", State: "incomplete", Completeness: "complete=false reasons=[body-missing]",
			Contract: "model", Uncertain: true, Expectation: "empty | unavailable"},
		{ID: "duplicate-header-node-join", Shape: "header-variants", Field: "request.headers.x",
			Observed: "one, two", Contract: "composer", Uncertain: false},
	}
	questions := BuildCorrectnessOpenQuestions(differences)
	if len(questions) != 1 {
		t.Fatalf("questions = %+v", questions)
	}
	if len(questions[0].Branches) != 2 {
		t.Fatalf("branches = %+v", questions[0].Branches)
	}
	if questions[0].Branches[0].Body != "empty" || questions[0].Branches[0].Count != 2 ||
		questions[0].Branches[0].State != "complete" {
		t.Fatalf("empty branch = %+v", questions[0].Branches[0])
	}
	if questions[0].Branches[1].Body != "unavailable" || questions[0].Branches[1].Count != 1 ||
		questions[0].Branches[1].State != "incomplete" {
		t.Fatalf("unavailable branch = %+v", questions[0].Branches[1])
	}
	if questions[0].ID != "uncertain-body-shape/post-empty/request.body.state" {
		t.Fatalf("question id = %q", questions[0].ID)
	}
}
