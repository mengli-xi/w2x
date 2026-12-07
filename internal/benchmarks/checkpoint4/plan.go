package checkpoint4

import (
	"fmt"
	"runtime"
)

// BuildTemplateReport 构造一份不含任何测量值的报告骨架。
//
// 它用于 `-plan` 与文档生成：场景清单、参数、字段形状都来自正式代码，不会因为手写模板与实现漂移
// 而对不上。所有指标保持零值（JSON null）。
func BuildTemplateReport(options Options) Report {
	scenarios := SelectScenarios(options.Scenarios)
	maxNoise := 0.0
	reports := make([]ScenarioReport, 0, len(scenarios))
	for _, scenario := range scenarios {
		plan := BuildScenarioPlan(scenario, options)
		if scenario.Noise != nil {
			if rate := scenario.Noise.RatePerSecond * options.NoiseScale; rate > maxNoise {
				maxNoise = rate
			}
		}
		waits := make([]WaitReport, 0, len(plan.Waits))
		for _, wait := range plan.Waits {
			waits = append(waits, WaitReport{
				Label:         wait.Label,
				Filter:        wait.Filter,
				ExpectedItems: wait.Count,
				Notes:         []string{"not measured (template)"},
			})
		}
		reports = append(reports, ScenarioReport{
			ID:               scenario.ID,
			Title:            scenario.Title,
			Description:      scenario.Description,
			Expected:         scenario.Expected,
			Status:           "skipped",
			Measured:         false,
			Reason:           "template only; run on a host with Whistle 2.10.9",
			StartedAt:        "",
			FinishedAt:       "",
			RequestCacheSize: effectiveRequestCacheSize(scenario),
			Noise:            templateNoise(scenario, options),
			Waits:            waits,
			Coverage:         CoverageReport{R31: "unknown"},
		})
	}
	return Report{
		SchemaVersion: ReportSchemaVersion,
		Kind:          ReportKind,
		Status:        StatusTemplate,
		Environment: Environment{
			Platform:  runtime.GOOS + "/" + runtime.GOARCH,
			GoVersion: runtime.Version(),
			Notes:     defaultMetricNotes(),
		},
		Parameters: Parameters{
			DurationSeconds:    durationSeconds(options),
			NoiseRatePerSecond: maxNoise,
			SampleIntervalMs:   options.SampleInterval.Milliseconds(),
			StatsIntervalMs:    options.StatsInterval.Milliseconds(),
			ScenarioFilter:     append([]string(nil), options.Scenarios...),
			Smoke:              options.Smoke,
			KeepRoot:           options.KeepRoot,
		},
		Scenarios:   reports,
		Invariants:  []Invariant{ResourceBaselineInvariant()},
		Limitations: defaultLimitations(),
	}
}

// templateNoise 返回模板里的噪声配置事实（不是测量值）。
func templateNoise(scenario Scenario, options Options) NoiseReport {
	if scenario.Noise == nil {
		return NoiseReport{}
	}
	return NoiseReport{
		RatePerSecond: scenario.Noise.RatePerSecond * options.NoiseScale,
		BodyBytes:     scenario.Noise.BodyBytes,
	}
}

// effectiveRequestCacheSize 返回场景实际的 reqCacheSize（0 按 Whistle 默认 3000 记录）。
func effectiveRequestCacheSize(scenario Scenario) int {
	if scenario.RequestCacheSize > 0 {
		return scenario.RequestCacheSize
	}
	return 3000
}

// durationSeconds 返回 Options.Duration 的秒数（模板只描述覆盖值；0 表示按场景定义）。
func durationSeconds(options Options) float64 {
	return options.Duration.Seconds()
}

// defaultMetricNotes 是 CPU/RSS 口径的固定说明。
func defaultMetricNotes() []string {
	return []string{
		"CPU% uses cumulative CPU time delta over the actual sampling window; one fully busy core is 100%.",
		"RSS values are sampled maxima, not continuous peaks.",
		"Get-data counts come from a counter injected into a copied Whistle installation.",
	}
}

// defaultLimitations 是每份报告都成立的限制。
func defaultLimitations() []string {
	return []string{
		"Single host, single Whistle 2.10.9 instance per scenario; results are not a cross-machine or SLA claim.",
		"HTTP-only fixture traffic through the Session proxy; no HTTPS MITM, SSE, WebSocket or gzip bodies.",
		"The harness copies and instruments a Whistle package to count get-data requests; the counter adds a small periodic file write per Whistle process.",
		"Session startup, session kill and process-table sampling themselves are outside the measured window.",
		"Scenario order is fixed and each scenario uses a fresh Session; cache and GC state are not carried across scenarios.",
		"cache-eviction needs the default 120s (or at least ~40s at 50 req/s with reqCacheSize=600) to reach Whistle cleanup; smoke mode does not prove R31.",
		"The repository sandbox cannot execute /bin/ps or start a real Whistle, so a template/pending report is not a measurement; checkpoint4.md only becomes evidence after a host run replaces the placeholders.",
		"The Whistle-side get-data counter is a benchmark-only patch in a copied installation; its file is flushed every 250ms, so the window edge has up to one flush interval of uncertainty.",
		"Observer poll/byte counters come from the 5s state-file writer (or summary.stats when a file was never sampled); they can lag the process by several seconds.",
		"Target latency includes harness pipe/JSON decoding and the wait command's own output path; it is not a product SLA or a proxy-only latency.",
		"When a run fails or -keep is set, the temporary root is preserved and its path is recorded in the JSON report; inspect it before deleting.",
	}
}

// WritePlan 写出 template JSON 与 Markdown，不启动任何进程。
func WritePlan(options Options) error {
	report := BuildTemplateReport(options)
	if err := WriteReport(options.OutPath, report); err != nil {
		return err
	}
	return writeMarkdown(options.MarkdownPath, report)
}

// writeMarkdown 原子写 Markdown 报告。
func writeMarkdown(path string, report Report) error {
	if path == "" {
		return fmt.Errorf("checkpoint4: markdown path is required")
	}
	return writeFileAtomic(path, MarshalMarkdown(report))
}
