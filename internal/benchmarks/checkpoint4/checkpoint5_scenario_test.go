package checkpoint4

import (
	"strings"
	"testing"
	"time"
)

// TestDefaultCheckpoint5ScenariosCoverRequest 覆盖六个场景与关键规模参数。
func TestDefaultCheckpoint5ScenariosCoverRequest(t *testing.T) {
	scenarios := DefaultCheckpoint5Scenarios()
	if len(scenarios) != 6 {
		t.Fatalf("scenarios = %d, want 6", len(scenarios))
	}
	ids := map[string]bool{}
	for _, scenario := range scenarios {
		ids[scenario.ID] = true
	}
	for _, id := range []string{
		Scenario5BackgroundOnly, Scenario5Search3000, Scenario5Search10000,
		Scenario5BodyRegex, Scenario5Detail, Scenario5Soak,
	} {
		if !ids[id] {
			t.Fatalf("missing scenario %s", id)
		}
	}
	background, _ := checkpoint5ScenarioByID(Scenario5BackgroundOnly)
	if background.Noise == nil || background.Noise.RatePerSecond != 20 || background.Noise.Method != "GET" {
		t.Fatalf("background-only noise = %+v, want 20 req/s GET like checkpoint 4 url-pushdown", background.Noise)
	}
	if background.Noise.PathPrefix != "/bench/noise/url" {
		t.Fatalf("background-only noise prefix = %q, want checkpoint 4's prefix", background.Noise.PathPrefix)
	}
	if len(background.Searches) != 0 || background.Soak != nil {
		t.Fatalf("background-only must not measure search or soak: %+v", background)
	}
	low, _ := checkpoint5ScenarioByID(Scenario5Search3000)
	high, _ := checkpoint5ScenarioByID(Scenario5Search10000)
	if low.RequestCacheSize != 3000 || low.Seed.Records != 3000 {
		t.Fatalf("search-cache-3000 = %+v", low)
	}
	if high.RequestCacheSize != 10000 || high.Seed.Records != 10000 {
		t.Fatalf("search-cache-10000 = %+v", high)
	}
	for _, scenario := range []Checkpoint5Scenario{low, high} {
		if scenario.Seed.HotEvery <= 0 || scenario.Seed.HotPrefix == "" {
			t.Fatalf("%s has no hot-record split: %+v", scenario.ID, scenario.Seed)
		}
		if !strings.Contains(Checkpoint5SearchHotNeedle, "hot") {
			t.Fatal("hot needle should be readable")
		}
		if len(scenario.Searches) != 2 {
			t.Fatalf("%s searches = %d, want pushdown + no-pushdown", scenario.ID, len(scenario.Searches))
		}
		if !scenario.Searches[0].ExpectPushdown || scenario.Searches[1].ExpectPushdown {
			t.Fatalf("%s pushdown expectation = %+v", scenario.ID, scenario.Searches)
		}
	}
	body, _ := checkpoint5ScenarioByID(Scenario5BodyRegex)
	if body.Seed.BodyBytes < 1024*1024-2*1024 || body.Seed.BodyBytes >= 1024*1024 {
		t.Fatalf("body size = %d, want just below Whistle's 1 MiB request-body retention limit", body.Seed.BodyBytes)
	}
	if body.Seed.BodyMarker != Checkpoint5BodyMarker {
		t.Fatalf("body marker = %q", body.Seed.BodyMarker)
	}
	for _, search := range body.Searches {
		if !search.AllowTimeout {
			t.Fatalf("body search %q must allow a recorded FILTER_EVALUATION_TIMEOUT", search.Label)
		}
	}
	detail, _ := checkpoint5ScenarioByID(Scenario5Detail)
	if len(detail.Details) != 2 {
		t.Fatalf("detail cases = %d, want small + large", len(detail.Details))
	}
	for _, item := range detail.Details {
		if item.Method() != "POST" {
			t.Fatalf("detail case %q method = %q, want POST for a bodied record", item.Label, item.Method())
		}
	}
	soak, _ := checkpoint5ScenarioByID(Scenario5Soak)
	if soak.Soak == nil || soak.Soak.Duration != 30*time.Minute {
		t.Fatalf("soak spec = %+v", soak.Soak)
	}
	if soak.Soak.FilterPrefix == "" || soak.Soak.Noise.RatePerSecond <= 0 {
		t.Fatalf("soak spec is incomplete: %+v", soak.Soak)
	}
}

// TestSelectCheckpoint5ScenariosKeepsOrder 覆盖筛选与顺序。
func TestSelectCheckpoint5ScenariosKeepsOrder(t *testing.T) {
	selected := SelectCheckpoint5Scenarios([]string{Scenario5Detail, Scenario5BackgroundOnly})
	if len(selected) != 2 {
		t.Fatalf("selected = %d", len(selected))
	}
	if selected[0].ID != Scenario5BackgroundOnly || selected[1].ID != Scenario5Detail {
		t.Fatalf("selection order = %s,%s; want default order", selected[0].ID, selected[1].ID)
	}
	if len(SelectCheckpoint5Scenarios(nil)) != 6 {
		t.Fatal("empty filter must select every scenario")
	}
}

// TestBuildCheckpoint5PlanScalesForSmoke 覆盖冒烟缩放与显式覆盖优先级。
func TestBuildCheckpoint5PlanScalesForSmoke(t *testing.T) {
	options, err := (Checkpoint5Options{Smoke: true, PlanOnly: true, Today: time.Now()}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	search, _ := checkpoint5ScenarioByID(Scenario5Search10000)
	plan := BuildCheckpoint5Plan(search, options)
	if plan.RequestCacheSize != 10000 {
		t.Fatalf("smoke must keep the session flag under test: cache=%d", plan.RequestCacheSize)
	}
	if plan.Seed.Records != checkpoint5SmokeSeedRecords {
		t.Fatalf("smoke seed records = %d, want %d", plan.Seed.Records, checkpoint5SmokeSeedRecords)
	}
	if plan.Seed.HotEvery != 50 {
		t.Fatalf("smoke hot interval = %d, want a proportionally smaller interval", plan.Seed.HotEvery)
	}
	body, _ := checkpoint5ScenarioByID(Scenario5BodyRegex)
	bodyPlan := BuildCheckpoint5Plan(body, options)
	if bodyPlan.Seed.Records != checkpoint5SmokeBodyRecords {
		t.Fatalf("smoke body records = %d", bodyPlan.Seed.Records)
	}
	if bodyPlan.Seed.BodyBytes != body.Seed.BodyBytes {
		t.Fatal("smoke must keep the near-limit body size: the regex needs bodies Whistle actually retains")
	}
	soak, _ := checkpoint5ScenarioByID(Scenario5Soak)
	soakPlan := BuildCheckpoint5Plan(soak, options)
	if soakPlan.Soak.Duration != checkpoint5SmokeSoakDuration {
		t.Fatalf("smoke soak duration = %s", soakPlan.Soak.Duration)
	}
	if soakPlan.Soak.Cycle != checkpoint5SmokeSoakCycle || soakPlan.Soak.SampleInterval != checkpoint5SmokeSoakSample {
		t.Fatalf("smoke soak timing = %+v", soakPlan.Soak)
	}
}

// TestBuildCheckpoint5PlanHonoursExplicitOverrides 覆盖命令行覆盖优先于冒烟缩放。
func TestBuildCheckpoint5PlanHonoursExplicitOverrides(t *testing.T) {
	options, err := (Checkpoint5Options{
		Smoke:              true,
		PlanOnly:           true,
		Records:            1234,
		BodyRegexBytes:     2 * 1024 * 1024,
		LargeBodyBytes:     2 << 20,
		SoakDuration:       2 * time.Minute,
		SoakCycle:          3 * time.Second,
		SoakSampleInterval: 9 * time.Second,
		Today:              time.Now(),
	}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	search, _ := checkpoint5ScenarioByID(Scenario5Search3000)
	if got := BuildCheckpoint5Plan(search, options).Seed.Records; got != 1234 {
		t.Fatalf("explicit records = %d, want 1234", got)
	}
	body, _ := checkpoint5ScenarioByID(Scenario5BodyRegex)
	bodyPlan := BuildCheckpoint5Plan(body, options)
	if bodyPlan.Seed.Records != 1234 || bodyPlan.Seed.BodyBytes != 2*1024*1024 {
		t.Fatalf("body plan = %+v", bodyPlan.Seed)
	}
	detail, _ := checkpoint5ScenarioByID(Scenario5Detail)
	detailPlan := BuildCheckpoint5Plan(detail, options)
	for _, item := range detailPlan.Details {
		if item.Label == "large-body" && item.BodyBytes != 2<<20 {
			t.Fatalf("large body = %d", item.BodyBytes)
		}
	}
	soak, _ := checkpoint5ScenarioByID(Scenario5Soak)
	soakPlan := BuildCheckpoint5Plan(soak, options)
	if soakPlan.Soak.Duration != 2*time.Minute || soakPlan.Soak.Cycle != 3*time.Second ||
		soakPlan.Soak.SampleInterval != 9*time.Second {
		t.Fatalf("soak plan = %+v", soakPlan.Soak)
	}
}

// TestCheckpoint5SeedPathSplitsHotRecords 覆盖热记录的路径分配。
func TestCheckpoint5SeedPathSplitsHotRecords(t *testing.T) {
	spec := SeedSpec{PathPrefix: "/p", HotPrefix: "/h", HotEvery: 4}
	for index := 0; index < 10; index++ {
		path := Checkpoint5SeedPath(spec, index)
		wantHot := index%4 == 0
		if gotHot := strings.HasPrefix(path, "/h/"); gotHot != wantHot {
			t.Fatalf("index %d path %q, hot=%t", index, path, gotHot)
		}
	}
	plain := Checkpoint5SeedPath(SeedSpec{PathPrefix: "/p"}, 7)
	if plain != "/p/7" {
		t.Fatalf("plain path = %q", plain)
	}
}

// TestCheckpoint5SeedCount 覆盖 detail 场景按用例数计算记录数。
func TestCheckpoint5SeedCount(t *testing.T) {
	detail, _ := checkpoint5ScenarioByID(Scenario5Detail)
	if got := Checkpoint5SeedCount(detail); got != len(detail.Details) {
		t.Fatalf("detail seed count = %d", got)
	}
	search, _ := checkpoint5ScenarioByID(Scenario5Search3000)
	if got := Checkpoint5SeedCount(search); got != 3000 {
		t.Fatalf("search seed count = %d", got)
	}
	background, _ := checkpoint5ScenarioByID(Scenario5BackgroundOnly)
	if got := Checkpoint5SeedCount(background); got != 0 {
		t.Fatalf("background seed count = %d, want 0", got)
	}
}

// TestCheckpoint5OptionsDefaultsAndPaths 覆盖默认值、报告路径与必填校验。
func TestCheckpoint5OptionsDefaultsAndPaths(t *testing.T) {
	full, err := (Checkpoint5Options{Binary: "/bin/true", WhistlePackage: "/tmp/whistle", Today: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	if full.OutPath != "docs/notes/benchmarks/checkpoint5-2026-11-10.json" ||
		full.MarkdownPath != "docs/notes/benchmarks/checkpoint5.md" {
		t.Fatalf("paths = %q / %q", full.OutPath, full.MarkdownPath)
	}
	if full.SearchRuns != DefaultCheckpoint5SearchRuns || full.DetailRuns != DefaultCheckpoint5DetailRuns {
		t.Fatalf("runs = %d/%d", full.SearchRuns, full.DetailRuns)
	}
	if full.SoakDuration != DefaultCheckpoint5SoakDuration || full.BodyRegexBytes != DefaultCheckpoint5BodyRegexBytes {
		t.Fatalf("soak/body defaults = %s / %d", full.SoakDuration, full.BodyRegexBytes)
	}
	smoke, err := (Checkpoint5Options{
		Smoke: true, Binary: "/bin/true", WhistlePackage: "/tmp/whistle",
		Today: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
	}).withDefaults()
	if err != nil {
		t.Fatalf("smoke withDefaults: %v", err)
	}
	if smoke.OutPath != "docs/notes/benchmarks/checkpoint5-smoke-2026-11-10.json" {
		t.Fatalf("smoke out = %q", smoke.OutPath)
	}
	plan, err := (Checkpoint5Options{PlanOnly: true}).withDefaults()
	if err != nil {
		t.Fatalf("plan withDefaults: %v", err)
	}
	if plan.OutPath != "docs/notes/benchmarks/checkpoint5-pending.json" {
		t.Fatalf("plan out = %q", plan.OutPath)
	}
	if _, err := (Checkpoint5Options{}).withDefaults(); err == nil {
		t.Fatal("a full run without -binary must be rejected")
	}
	if _, err := (Checkpoint5Options{Binary: "/bin/true"}).withDefaults(); err == nil {
		t.Fatal("a full run without -whistle-package must be rejected")
	}
	if _, err := (Checkpoint5Options{PlanOnly: true, Scenarios: []string{"nope"}}).withDefaults(); err == nil {
		t.Fatal("an unknown scenario must be rejected, not silently skipped")
	}
}

// TestCheckpoint5OptionsRunnerMapping 覆盖共享编排参数的映射。
//
// 这类映射是本项目历史上出过问题的位置（默认值只补在内部副本上、生产装配为 nil）。这里断言每个
// 会被 runner 使用的字段都真的从 Checkpoint5Options 透传，而不是留在零值。
func TestCheckpoint5OptionsRunnerMapping(t *testing.T) {
	options, err := (Checkpoint5Options{
		Binary:         "/tmp/w2x",
		WhistlePackage: "/tmp/whistle",
		NodeBin:        "/tmp/node",
		Root:           "/tmp/root",
		Smoke:          true,
		KeepRoot:       true,
		NoiseScale:     0.5,
		LogWriter:      discardWriter{},
	}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	runner := options.runnerOptions()
	if runner.Binary != "/tmp/w2x" || runner.WhistlePackage != "/tmp/whistle" || runner.NodeBin != "/tmp/node" {
		t.Fatalf("binary wiring = %+v", runner)
	}
	if runner.Root != "/tmp/root" || !runner.Smoke || !runner.KeepRoot || runner.NoiseScale != 0.5 {
		t.Fatalf("run flags wiring = %+v", runner)
	}
	if runner.SampleInterval != options.SampleInterval || runner.StatsInterval != options.StatsInterval {
		t.Fatalf("sampling wiring = %+v", runner)
	}
	if runner.ReadyTimeout <= 0 || runner.KillTimeout <= 0 || runner.LogWriter == nil {
		t.Fatalf("timeouts/log wiring = %+v", runner)
	}
	if runner.Duration != 0 {
		t.Fatalf("checkpoint5 must not use checkpoint4's scenario window: duration=%s", runner.Duration)
	}
}

// TestApplyCheckpoint5Env 覆盖环境变量覆盖与非法值。
func TestApplyCheckpoint5Env(t *testing.T) {
	env := map[string]string{
		"W2X_BENCH_BINARY":              "/tmp/w2x",
		"W2X_BENCH_WHISTLE_PACKAGE":     "/tmp/whistle",
		"W2X_BENCH_SCENARIOS":           "background-only, soak-wait-cycles",
		"W2X_BENCH_SMOKE":               "1",
		"W2X_BENCH_DURATION":            "5m",
		"W2X_BENCH_C5_SEARCH_RUNS":      "3",
		"W2X_BENCH_C5_DETAIL_RUNS":      "2",
		"W2X_BENCH_C5_SOAK_CYCLE":       "4s",
		"W2X_BENCH_C5_RECORDS":          "77",
		"W2X_BENCH_C5_BODY_REGEX_BYTES": "1024",
		"W2X_BENCH_C5_LARGE_BODY_BYTES": "2048",
		"W2X_BENCH_C5_CHECKPOINT4":      "/tmp/cp4.json",
	}
	lookup := func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
	options, err := ApplyCheckpoint5Env(Checkpoint5Options{}, lookup)
	if err != nil {
		t.Fatalf("ApplyCheckpoint5Env: %v", err)
	}
	if options.Binary != "/tmp/w2x" || options.WhistlePackage != "/tmp/whistle" || !options.Smoke {
		t.Fatalf("shared env wiring = %+v", options)
	}
	if len(options.Scenarios) != 2 || options.Scenarios[1] != Scenario5Soak {
		t.Fatalf("scenarios = %v", options.Scenarios)
	}
	if options.SoakDuration != 5*time.Minute {
		t.Fatalf("W2X_BENCH_DURATION must shorten the soak: %s", options.SoakDuration)
	}
	if options.SearchRuns != 3 || options.DetailRuns != 2 || options.SoakCycle != 4*time.Second || options.Records != 77 {
		t.Fatalf("c5 env wiring = %+v", options)
	}
	if options.BodyRegexBytes != 1024 || options.LargeBodyBytes != 2048 {
		t.Fatalf("body env wiring = %+v", options)
	}
	if options.Checkpoint4ReportPath != "/tmp/cp4.json" {
		t.Fatalf("checkpoint4 path = %q", options.Checkpoint4ReportPath)
	}
	for _, bad := range []map[string]string{
		{"W2X_BENCH_C5_SEARCH_RUNS": "0"},
		{"W2X_BENCH_C5_DETAIL_RUNS": "-1"},
		{"W2X_BENCH_C5_SOAK_CYCLE": "soon"},
		{"W2X_BENCH_C5_RECORDS": "many"},
		{"W2X_BENCH_C5_BODY_REGEX_BYTES": "0"},
	} {
		_, err := ApplyCheckpoint5Env(Checkpoint5Options{}, func(key string) (string, bool) {
			value, ok := bad[key]
			return value, ok
		})
		if err == nil {
			t.Fatalf("expected an error for %v, got none", bad)
		}
	}
}

// discardWriter 丢弃输出，用于构造带日志的选项。
type discardWriter struct{}

// Write 实现 io.Writer。
func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
