package checkpoint4

// 本文件是检查点 5 报告的 schema、模板骨架与序列化。
//
// 与检查点 4 共用底层类型：`Environment`、`ProcessCost`、`StatsAggregate`、`LoadAverage`、
// `GetDataReport`、`CleanupReport`、`Invariant`、`Finding` 与 `writeFileAtomic`。两套报告的 JSON 是
// 独立文件（`checkpoint5-<日期>.json` / `checkpoint5-pending.json`），schema 也各自演进，避免检查点 4
// 的历史结果被本工作包的字段变化改义。
//
// 职责边界：只做形状与序列化，不含任何测量值；模板模式的指标必须是 null 而不是 0。

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
)

// Checkpoint5ReportSchemaVersion 是检查点 5 报告 JSON 的 schema 版本。
const Checkpoint5ReportSchemaVersion = 1

// Checkpoint5ReportKind 是检查点 5 报告文件的固定种类标识。
const Checkpoint5ReportKind = "checkpoint5-performance-benchmark"

// Checkpoint5Report 是一次检查点 5 harness 运行的完整聚合结果。
//
// 它只保存场景配置、计数与聚合指标，不保存流量正文、headers、token 或完整状态文件内容。
type Checkpoint5Report struct {
	// SchemaVersion 固定为 Checkpoint5ReportSchemaVersion。
	SchemaVersion int `json:"schemaVersion"`
	// Kind 固定为 Checkpoint5ReportKind。
	Kind string `json:"kind"`
	// Status 是 template/smoke/full。
	Status string `json:"status"`
	// StartedAt 与 FinishedAt 是本次 harness 的起止时刻（canonical UTC 毫秒）。
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	// Environment 是运行环境与口径说明。
	Environment Environment `json:"environment"`
	// Parameters 是本次实际生效的参数。
	Parameters Checkpoint5Parameters `json:"parameters"`
	// Scenarios 是各场景的测量结果。
	Scenarios []Checkpoint5ScenarioReport `json:"scenarios"`
	// Comparison 是与检查点 4 报告的对照。
	Comparison Checkpoint5Comparison `json:"comparison"`
	// Invariants 是硬门槛的判定与证据。
	Invariants []Invariant `json:"invariants"`
	// Findings 是需要复核但不改变退出码的事实。
	Findings []Finding `json:"findings"`
	// Limitations 是本次运行的边界说明。
	Limitations []string `json:"limitations"`
	// Error 是 harness 自身失败的原因；非空时退出码非零。
	Error string `json:"error,omitempty"`
}

// Checkpoint5Parameters 是检查点 5 实际生效的参数。
type Checkpoint5Parameters struct {
	// SampleIntervalMs 是进程表采样间隔。
	SampleIntervalMs int64 `json:"sampleIntervalMs"`
	// StatsIntervalMs 是 `session stats` 采样间隔。
	StatsIntervalMs int64 `json:"statsIntervalMs"`
	// SearchRuns 是每个 search 用例的重复次数。
	SearchRuns int `json:"searchRuns"`
	// DetailRuns 是每个 detail 用例的重复次数。
	DetailRuns int `json:"detailRuns"`
	// SoakDurationSeconds 是 soak 总时长。
	SoakDurationSeconds float64 `json:"soakDurationSeconds"`
	// SoakCycleSeconds 是 soak 轮间隔。
	SoakCycleSeconds float64 `json:"soakCycleSeconds"`
	// SoakSampleIntervalSeconds 是 soak 资源采样间隔。
	SoakSampleIntervalSeconds float64 `json:"soakSampleIntervalSeconds"`
	// LargeBodyBytes 是 detail 大正文大小。
	LargeBodyBytes int `json:"largeBodyBytes"`
	// BodyRegexBytes 是 body 正则场景的正文大小。
	BodyRegexBytes int `json:"bodyRegexBytes"`
	// RecordsOverride 是命令行覆盖的灌入记录数；0 表示按场景定义。
	RecordsOverride int `json:"recordsOverride"`
	// NoiseRatePerSecond 是本次最大背景噪声速率（含缩放）。
	NoiseRatePerSecond float64 `json:"noiseRatePerSecond"`
	// ScenarioFilter 是本次选择的场景 ID；空表示全部。
	ScenarioFilter []string `json:"scenarioFilter"`
	// Smoke 表示冒烟模式。
	Smoke bool `json:"smoke"`
	// KeepRoot 表示是否保留临时目录（失败时总是保留）。
	KeepRoot bool `json:"keepRoot"`
	// Checkpoint4Report 是用于对照的检查点 4 报告路径。
	Checkpoint4Report string `json:"checkpoint4Report,omitempty"`
	// Root 是本次临时目录（仅在保留时记录）。
	Root string `json:"root,omitempty"`
}

// Checkpoint5ScenarioReport 是一个检查点 5 场景的测量结果。
type Checkpoint5ScenarioReport struct {
	// ID 是稳定场景标识。
	ID string `json:"id"`
	// Title 是简短标题。
	Title string `json:"title"`
	// Description 是配置说明。
	Description string `json:"description"`
	// Expected 是本场景要观察的行为。
	Expected string `json:"expected"`
	// Status 是 ok/failed/skipped。
	Status string `json:"status"`
	// Measured 表示本场景真的进入了测量阶段。
	Measured bool `json:"measured"`
	// Reason 是 failed/skipped 的原因。
	Reason string `json:"reason,omitempty"`
	// StartedAt 与 FinishedAt 是场景起止时刻。
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	// DurationMs 是场景实际耗时。
	DurationMs int64 `json:"durationMs"`
	// RequestCacheSize 是 Session 的 reqCacheSize。
	RequestCacheSize int `json:"requestCacheSize"`
	// Seed 是灌缓存事实。
	Seed SeedReport `json:"seed"`
	// Noise 是背景负载事实。
	Noise NoiseReport `json:"noise"`
	// Whistle 是 Whistle 主进程的资源采样。
	Whistle ProcessCost `json:"whistle"`
	// SessionStats 是 `session stats` 样本的聚合。
	SessionStats StatsAggregate `json:"sessionStats"`
	// Searches 是 search 用例的聚合。
	Searches []Checkpoint5SearchCase `json:"searches"`
	// Details 是 detail 用例的聚合。
	Details []Checkpoint5DetailCase `json:"details"`
	// Soak 是 soak 聚合；非 soak 场景为 null。
	Soak *Checkpoint5SoakReport `json:"soak"`
	// GetData 是 Whistle 侧与观察侧的 get-data 计数。
	GetData GetDataReport `json:"getData"`
	// LoadAverage 是场景窗口的负载采样。
	LoadAverage LoadAverage `json:"loadAverage"`
	// Errors 是场景内的功能错误。
	Errors []string `json:"errors"`
	// Cleanup 是 `session kill` 与残留检查。
	Cleanup CleanupReport `json:"cleanup"`
	// Findings 是本场景发现的事实。
	Findings []Finding `json:"findings"`
}

// SeedReport 是灌缓存负载的事实。
type SeedReport struct {
	// TargetRecords 是计划写入的记录数。
	TargetRecords int `json:"targetRecords"`
	// Sent 是客户端成功发出的请求数。
	Sent int64 `json:"sent"`
	// Errors 是失败（最终未写入）的请求数。
	Errors int64 `json:"errors"`
	// BodyBytes 是每条请求的正文大小。
	BodyBytes int `json:"bodyBytes"`
	// BackendRequests 是 fixture 后端实际收到的请求数。
	BackendRequests int64 `json:"backendRequests"`
	// DurationMs 是灌数据耗时。
	DurationMs int64 `json:"durationMs"`
	// Note 是额外事实（例如“缓存里实际只有 N 条”）。
	Note string `json:"note,omitempty"`
}

// WriteCheckpoint5Report 原子地把报告写到 path。
func WriteCheckpoint5Report(path string, report Checkpoint5Report) error {
	if path == "" {
		return errors.New("checkpoint5: report path is required")
	}
	data, err := MarshalCheckpoint5Report(report)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data)
}

// MarshalCheckpoint5Report 规范化并序列化报告（缩进两格、末尾换行）。
func MarshalCheckpoint5Report(report Checkpoint5Report) ([]byte, error) {
	normalizeCheckpoint5Report(&report)
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// normalizeCheckpoint5Report 把 nil 切片/映射补齐成空集合，保证 JSON 形状稳定。
func normalizeCheckpoint5Report(report *Checkpoint5Report) {
	if report.Scenarios == nil {
		report.Scenarios = []Checkpoint5ScenarioReport{}
	}
	if report.Invariants == nil {
		report.Invariants = []Invariant{}
	}
	if report.Findings == nil {
		report.Findings = []Finding{}
	}
	if report.Limitations == nil {
		report.Limitations = []string{}
	}
	if report.Environment.Notes == nil {
		report.Environment.Notes = []string{}
	}
	if report.Environment.LoadAverage.Samples == nil {
		report.Environment.LoadAverage.Samples = []LoadSample{}
	}
	if report.Parameters.ScenarioFilter == nil {
		report.Parameters.ScenarioFilter = []string{}
	}
	if report.Comparison.Rows == nil {
		report.Comparison.Rows = []Checkpoint5ComparisonRow{}
	}
	for index := range report.Scenarios {
		scenario := &report.Scenarios[index]
		if scenario.Searches == nil {
			scenario.Searches = []Checkpoint5SearchCase{}
		}
		if scenario.Details == nil {
			scenario.Details = []Checkpoint5DetailCase{}
		}
		if scenario.Errors == nil {
			scenario.Errors = []string{}
		}
		if scenario.Findings == nil {
			scenario.Findings = []Finding{}
		}
		if scenario.SessionStats.FailureReasons == nil {
			scenario.SessionStats.FailureReasons = []string{}
		}
		if scenario.GetData.CounterPIDs == nil {
			scenario.GetData.CounterPIDs = []int{}
		}
		if scenario.Cleanup.IdentityChecks == nil {
			scenario.Cleanup.IdentityChecks = []IdentityCheck{}
		}
		if scenario.Cleanup.ResidualArtifacts == nil {
			scenario.Cleanup.ResidualArtifacts = []string{}
		}
		if scenario.Cleanup.ReceiptResources == nil {
			scenario.Cleanup.ReceiptResources = map[string]string{}
		}
		if scenario.Cleanup.Notes == nil {
			scenario.Cleanup.Notes = []string{}
		}
		if scenario.LoadAverage.Samples == nil {
			scenario.LoadAverage.Samples = []LoadSample{}
		}
		for searchIndex := range scenario.Searches {
			search := &scenario.Searches[searchIndex]
			if search.ErrorCodes == nil {
				search.ErrorCodes = []string{}
			}
			if search.Results == nil {
				search.Results = []Checkpoint5SearchRun{}
			}
		}
		for detailIndex := range scenario.Details {
			detail := &scenario.Details[detailIndex]
			if detail.ErrorCodes == nil {
				detail.ErrorCodes = []string{}
			}
			if detail.Results == nil {
				detail.Results = []Checkpoint5DetailRun{}
			}
		}
		if scenario.Soak != nil {
			if scenario.Soak.Samples == nil {
				scenario.Soak.Samples = []Checkpoint5SoakSample{}
			}
			if scenario.Soak.FailureSamples == nil {
				scenario.Soak.FailureSamples = []string{}
			}
			if scenario.Soak.Stability.Metrics == nil {
				scenario.Soak.Stability.Metrics = []Checkpoint5SoakMetricTrend{}
			}
			if scenario.Soak.Stability.Notes == nil {
				scenario.Soak.Stability.Notes = []string{}
			}
			if scenario.Soak.Stability.Criteria == nil {
				scenario.Soak.Stability.Criteria = []string{}
			}
		}
	}
}

// defaultCheckpoint5MetricNotes 是检查点 5 的 CPU/RSS 口径说明。
func defaultCheckpoint5MetricNotes() []string {
	return []string{
		"CPU% uses cumulative CPU time delta over the actual sampling window; one fully busy core is 100%.",
		"RSS and FD values are sampled maxima, not continuous peaks.",
		"search/detail latency is the end-to-end CLI process wall time, including process start, Whistle reads, projection and JSON output.",
		"readBytes/scannedCount/matchedCount come from the search summary of each run; they are not derived by the harness.",
		"Observer goroutines come from the 5s observer state file, so they can lag the process by up to one write interval.",
		"Get-data counts come from a counter injected into a copied Whistle installation.",
	}
}

// defaultCheckpoint5Limitations 是每份检查点 5 报告都成立的限制。
func defaultCheckpoint5Limitations() []string {
	return []string{
		"Single host, single Whistle 2.10.9 instance per scenario; results are not a cross-machine or SLA claim.",
		"HTTP-only fixture traffic through the Session proxy; no HTTPS MITM, SSE, WebSocket or gzip bodies.",
		"search latency includes CLI process startup and JSON rendering; it is not a proxy-only latency.",
		"Whistle 2.10.9 keeps request bodies only up to 1 MiB by default (larger bodies are dropped as body:false); the body-regex scenario seeds bodies just below that retention limit, so it measures regex cost on retained bodies, not the 3 MiB per-field match limit.",
		"Whistle keeps records in its reqCacheSize; the seeded record count is the intended cache content, not a guaranteed one. The report prints how many records the backend actually received.",
		"The harness copies and instruments a Whistle package to count get-data requests; the counter adds a small periodic file write per Whistle process.",
		"Session startup, session kill and process-table sampling themselves are outside the measured windows.",
		"Each scenario uses a fresh Session; cache and GC state are not carried across scenarios.",
		"FD sampling uses lsof on darwin and /proc/<pid>/fd on linux; entries are null when the platform source is unavailable, never 0.",
		"Soak stability thresholds only describe trends; they are not pass/fail gates (ADR 0019 R34, ADR 0020 R43).",
		"The repository sandbox cannot execute /bin/ps or start a real Whistle, so a template/pending report is not a measurement.",
		"Comparison with checkpoint 4 uses a previous run's numbers on the same host class, not a simultaneous run; load average and GC state differ.",
		"When a run fails or -keep is set, the temporary root is preserved and its path is recorded in the JSON report.",
	}
}

// BuildCheckpoint5TemplateReport 构造一份不含任何测量值的报告骨架。
//
// 它用于 `-plan` 与文档生成：场景清单、规模、参数与字段形状都来自正式代码，不会因为手写模板与实现
// 漂移而对不上。所有指标保持零值（JSON null）。
func BuildCheckpoint5TemplateReport(options Checkpoint5Options) Checkpoint5Report {
	scenarios := SelectCheckpoint5Scenarios(options.Scenarios)
	maxNoise := 0.0
	reports := make([]Checkpoint5ScenarioReport, 0, len(scenarios))
	for _, scenario := range scenarios {
		plan := BuildCheckpoint5Plan(scenario, options)
		if plan.Noise != nil {
			if rate := plan.Noise.RatePerSecond * options.NoiseScale; rate > maxNoise {
				maxNoise = rate
			}
		}
		if plan.Soak != nil {
			if rate := plan.Soak.Noise.RatePerSecond * options.NoiseScale; rate > maxNoise {
				maxNoise = rate
			}
		}
		report := Checkpoint5ScenarioReport{
			ID:               plan.ID,
			Title:            plan.Title,
			Description:      plan.Description,
			Expected:         plan.Expected,
			Status:           "skipped",
			Measured:         false,
			Reason:           "template only; run on a host with Whistle 2.10.9",
			RequestCacheSize: plan.RequestCacheSize,
			Seed: SeedReport{
				TargetRecords: Checkpoint5SeedCount(plan),
				BodyBytes:     plan.Seed.BodyBytes,
				Note:          "not measured (template)",
			},
			Noise:    checkpoint5TemplateNoise(plan.Noise, options.NoiseScale),
			Searches: make([]Checkpoint5SearchCase, 0, len(plan.Searches)),
			Details:  make([]Checkpoint5DetailCase, 0, len(plan.Details)),
		}
		for _, search := range plan.Searches {
			report.Searches = append(report.Searches, Checkpoint5SearchCase{
				Label:          search.Label,
				Filter:         search.Filter,
				ExpectPushdown: search.ExpectPushdown,
			})
		}
		for _, detail := range plan.Details {
			report.Details = append(report.Details, Checkpoint5DetailCase{
				Label:     detail.Label,
				Path:      detail.Path,
				BodyBytes: detail.BodyBytes,
			})
		}
		if plan.Soak != nil {
			report.Soak = &Checkpoint5SoakReport{
				Samples:        []Checkpoint5SoakSample{},
				FailureSamples: []string{},
				Stability: Checkpoint5SoakStability{
					Criteria: checkpoint5StabilityCriteria(),
					Metrics:  []Checkpoint5SoakMetricTrend{},
					Notes:    []string{"not measured (template)"},
					Verdict:  "no-samples",
				},
			}
			report.Noise = checkpoint5TemplateNoise(&plan.Soak.Noise, options.NoiseScale)
		}
		reports = append(reports, report)
	}
	return Checkpoint5Report{
		SchemaVersion: Checkpoint5ReportSchemaVersion,
		Kind:          Checkpoint5ReportKind,
		Status:        StatusTemplate,
		Environment: Environment{
			Platform:  runtime.GOOS + "/" + runtime.GOARCH,
			GoVersion: runtime.Version(),
			Notes:     defaultCheckpoint5MetricNotes(),
		},
		Parameters:  checkpoint5Parameters(options, maxNoise),
		Scenarios:   reports,
		Comparison:  BuildCheckpoint5Comparison("", nil, "template: no checkpoint 4 report was read", nil, 0),
		Invariants:  []Invariant{ResourceBaselineInvariant()},
		Limitations: defaultCheckpoint5Limitations(),
	}
}

// checkpoint5TemplateNoise 返回模板里的噪声配置事实（不是测量值）。
func checkpoint5TemplateNoise(noise *NoiseSpec, scale float64) NoiseReport {
	if noise == nil {
		return NoiseReport{}
	}
	return NoiseReport{RatePerSecond: noise.RatePerSecond * scale, BodyBytes: noise.BodyBytes}
}

// checkpoint5Parameters 把选项投影成报告参数。
func checkpoint5Parameters(options Checkpoint5Options, maxNoise float64) Checkpoint5Parameters {
	return Checkpoint5Parameters{
		SampleIntervalMs:          options.SampleInterval.Milliseconds(),
		StatsIntervalMs:           options.StatsInterval.Milliseconds(),
		SearchRuns:                options.SearchRuns,
		DetailRuns:                options.DetailRuns,
		SoakDurationSeconds:       options.SoakDuration.Seconds(),
		SoakCycleSeconds:          options.SoakCycle.Seconds(),
		SoakSampleIntervalSeconds: options.SoakSampleInterval.Seconds(),
		LargeBodyBytes:            options.LargeBodyBytes,
		BodyRegexBytes:            options.BodyRegexBytes,
		RecordsOverride:           options.Records,
		NoiseRatePerSecond:        maxNoise,
		ScenarioFilter:            append([]string(nil), options.Scenarios...),
		Smoke:                     options.Smoke,
		KeepRoot:                  options.KeepRoot,
		Checkpoint4Report:         options.Checkpoint4ReportPath,
	}
}

// WriteCheckpoint5Plan 写出 template JSON 与 Markdown，不启动任何进程。
func WriteCheckpoint5Plan(options Checkpoint5Options) error {
	report := BuildCheckpoint5TemplateReport(options)
	if err := WriteCheckpoint5Report(options.OutPath, report); err != nil {
		return err
	}
	return writeCheckpoint5Markdown(options.MarkdownPath, report)
}

// writeCheckpoint5Markdown 原子写检查点 5 的 Markdown 报告。
func writeCheckpoint5Markdown(path string, report Checkpoint5Report) error {
	if path == "" {
		return fmt.Errorf("checkpoint5: markdown path is required")
	}
	return writeFileAtomic(path, MarshalCheckpoint5Markdown(report))
}
