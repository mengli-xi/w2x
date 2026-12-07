package checkpoint4

import (
	"strings"
	"testing"
	"time"
)

// TestDefaultScenariosCoverCheckpoint4 覆盖六个场景与关键配置。
func TestDefaultScenariosCoverCheckpoint4(t *testing.T) {
	scenarios := DefaultScenarios()
	if len(scenarios) != 6 {
		t.Fatalf("scenarios = %d, want 6", len(scenarios))
	}
	ids := map[string]bool{}
	for _, scenario := range scenarios {
		ids[scenario.ID] = true
		if scenario.Duration <= 0 {
			t.Fatalf("%s has no duration", scenario.ID)
		}
	}
	for _, id := range []string{
		ScenarioIdleBaseline, ScenarioURLPushdown, ScenarioNoPushdown,
		ScenarioParallel3, ScenarioBodyFilter, ScenarioCacheEviction,
	} {
		if !ids[id] {
			t.Fatalf("missing scenario %s", id)
		}
	}
	eviction, ok := scenarioByID(ScenarioCacheEviction)
	if !ok || eviction.RequestCacheSize != 600 {
		t.Fatalf("cache-eviction = %+v", eviction)
	}
	body, _ := scenarioByID(ScenarioBodyFilter)
	if body.Noise == nil || body.Noise.BodyBytes < 10*1024 {
		t.Fatalf("body-filter noise = %+v", body.Noise)
	}
	idle, _ := scenarioByID(ScenarioIdleBaseline)
	if idle.Noise != nil || len(idle.Waits) != 0 {
		t.Fatalf("idle baseline = %+v", idle)
	}
}

// TestBuildScenarioPlanSchedulesTargetsInsideWindow 覆盖目标数与时序：目标都早于窗口结束，
// --count 与目标数一致（场景 6 例外）。
func TestBuildScenarioPlanSchedulesTargetsInsideWindow(t *testing.T) {
	options, err := (Options{Duration: 20 * time.Second, PlanOnly: true, Today: time.Now()}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	for _, scenario := range DefaultScenarios() {
		plan := BuildScenarioPlan(scenario, options)
		for _, wait := range plan.Waits {
			if scenario.ID == ScenarioCacheEviction {
				if len(wait.Targets) != 0 || wait.Timeout < 20*time.Second {
					t.Fatalf("eviction wait = %+v", wait)
				}
				continue
			}
			if wait.Count != len(wait.Targets) {
				t.Fatalf("%s/%s count=%d targets=%d", scenario.ID, wait.Label, wait.Count, len(wait.Targets))
			}
			if len(wait.Targets) == 0 {
				t.Fatalf("%s/%s has no targets", scenario.ID, wait.Label)
			}
			for _, target := range wait.Targets {
				if target.At <= 0 || target.At >= 20*time.Second {
					t.Fatalf("%s/%s target at %v is outside the window", scenario.ID, wait.Label, target.At)
				}
			}
		}
	}
}

// TestBodyTargetCarriesMarker 覆盖 body filter 场景的目标正文标记。
func TestBodyTargetCarriesMarker(t *testing.T) {
	scenario, _ := scenarioByID(ScenarioBodyFilter)
	plan := BuildScenarioPlan(scenario, Options{Duration: 30 * time.Second, PlanOnly: true})
	targets := plan.Waits[0].Targets
	if len(targets) == 0 {
		t.Fatal("body-filter has no targets")
	}
	for _, target := range targets {
		if target.BodyMarker != "W2XBNEEDLE" || target.BodyBytes < 1024 {
			t.Fatalf("target = %+v", target)
		}
	}
}

// TestSelectScenariosKeepsOrder 覆盖筛选保持定义顺序。
func TestSelectScenariosKeepsOrder(t *testing.T) {
	selected := SelectScenarios([]string{ScenarioParallel3, ScenarioIdleBaseline})
	if len(selected) != 2 || selected[0].ID != ScenarioIdleBaseline ||
		selected[1].ID != ScenarioParallel3 {
		t.Fatalf("selected = %+v", selected)
	}
	if len(SelectScenarios(nil)) != 6 {
		t.Fatal("empty filter must select all scenarios")
	}
}

// TestApplyEnvParsesOverrides 覆盖环境变量覆盖与非法值拒绝。
func TestApplyEnvParsesOverrides(t *testing.T) {
	env := map[string]string{
		"W2X_BENCH_DURATION":        "12s",
		"W2X_BENCH_SCENARIOS":       "idle-baseline, url-pushdown",
		"W2X_BENCH_SMOKE":           "true",
		"W2X_BENCH_NOISE_SCALE":     "0.5",
		"W2X_BENCH_SAMPLE_INTERVAL": "250ms",
		"W2X_BENCH_STATS_INTERVAL":  "2",
	}
	options, err := ApplyEnv(Options{}, func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	})
	if err != nil {
		t.Fatalf("ApplyEnv: %v", err)
	}
	if options.Duration != 12*time.Second || !options.Smoke || options.NoiseScale != 0.5 {
		t.Fatalf("options = %+v", options)
	}
	if len(options.Scenarios) != 2 || options.Scenarios[0] != ScenarioIdleBaseline {
		t.Fatalf("scenarios = %v", options.Scenarios)
	}
	if options.SampleInterval != 250*time.Millisecond || options.StatsInterval != 2*time.Second {
		t.Fatalf("intervals = %v/%v", options.SampleInterval, options.StatsInterval)
	}
	if _, err := ApplyEnv(Options{}, func(key string) (string, bool) {
		return "not-a-duration", key == "W2X_BENCH_DURATION"
	}); err == nil || !strings.Contains(err.Error(), "W2X_BENCH_DURATION") {
		t.Fatalf("invalid duration error = %v", err)
	}
}

// TestWithDefaultsValidatesRequiredInputs 覆盖必填项与未知场景。
func TestWithDefaultsValidatesRequiredInputs(t *testing.T) {
	if _, err := (Options{}).withDefaults(); err == nil {
		t.Fatal("missing binary/package must be rejected")
	}
	if _, err := (Options{Binary: "w2x", WhistlePackage: "/tmp/whistle", Scenarios: []string{"nope"}}).withDefaults(); err == nil {
		t.Fatal("unknown scenario must be rejected")
	}
	options, err := (Options{
		Binary: "w2x", WhistlePackage: "/tmp/whistle", PlanOnly: true,
		Today: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC),
	}).withDefaults()
	if err != nil {
		t.Fatalf("plan-only defaults: %v", err)
	}
	if options.OutPath != "docs/notes/benchmarks/checkpoint4-pending.json" {
		t.Fatalf("plan-only out path = %s", options.OutPath)
	}
	if options.SampleInterval != DefaultSampleInterval || options.StatsInterval != DefaultStatsInterval {
		t.Fatalf("intervals = %v/%v", options.SampleInterval, options.StatsInterval)
	}
}

// TestR31Outcome 覆盖 R31 两个闭合结论。
func TestR31Outcome(t *testing.T) {
	if outcome, _ := R31Outcome([]string{"no-eviction-ledger", "anchor-evicted-reanchored"}, ""); outcome != "reanchored" {
		t.Fatalf("outcome = %s", outcome)
	}
	if outcome, _ := R31Outcome(nil, "OBSERVATION_BOUNDARY_LOST"); outcome != "boundary-lost" {
		t.Fatalf("outcome = %s", outcome)
	}
	if outcome, _ := R31Outcome([]string{"no-eviction-ledger"}, ""); outcome != "none" {
		t.Fatalf("outcome = %s", outcome)
	}
}
