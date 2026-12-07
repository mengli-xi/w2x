package checkpoint4

// 本文件把检查点 5 报告渲染成 `benchmarks/checkpoint5.md`。
//
// 模板与正式结果共用同一份渲染：`-plan` 生成骨架（所有数值列是“—”），宿主机完整运行用同一条 `-md`
// 路径覆盖它，协调者不需要手工誊抄数字。渲染只读报告字段，不重新计算指标——报告与文档必须一致。

import (
	"fmt"
	"strings"
)

// MarshalCheckpoint5Markdown 把检查点 5 报告渲染成 Markdown。
func MarshalCheckpoint5Markdown(report Checkpoint5Report) []byte {
	var builder strings.Builder
	builder.WriteString("# 检查点 5 性能报告\n\n")
	builder.WriteString("- 状态：" + reportStatusText(report.Status) + "\n")
	builder.WriteString("- 运行区间：" + fallback(report.StartedAt, "—") + " 至 " + fallback(report.FinishedAt, "—") + "\n")
	builder.WriteString("- 原始聚合数据：同目录的 `checkpoint5-<日期>.json`\n")
	builder.WriteString("- 结论边界：数值只出报告，不设门槛（ADR 0019 R34、ADR 0020 R42/R43）；" +
		"soak 的平稳性只是趋势描述，不改变退出码。\n")
	if report.Status == StatusTemplate {
		builder.WriteString("- 本文件由 `go run -tags benchmark ./scripts/benchmark/checkpoint5 -plan` 生成，是报告模板；" +
			"表中的 `—` 表示未测量，不是测得 0。宿主机完整运行会用同一条 `-md` 路径覆盖它。\n")
	}
	builder.WriteString("\n")

	builder.WriteString("## 怎么跑\n\n")
	builder.WriteString("```bash\n")
	builder.WriteString("# 宿主机完整运行（背景 60s + 两个缓存规模 + body 正则 + detail + 30 分钟 soak）\n")
	builder.WriteString("make build\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/checkpoint5 \\\n")
	builder.WriteString("  -binary ./bin/w2x \\\n")
	builder.WriteString("  -whistle-package \"$(npm root -g)/whistle\" \\\n")
	builder.WriteString("  -checkpoint4 docs/notes/benchmarks/checkpoint4-2026-11-07.json \\\n")
	builder.WriteString("  -out docs/notes/benchmarks/checkpoint5-$(date +%F).json \\\n")
	builder.WriteString("  -md  docs/notes/benchmarks/checkpoint5.md\n\n")
	builder.WriteString("# 冒烟（一条命令，每阶段缩小规模；只验证 harness 自身，不出性能结论）\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/checkpoint5 -smoke \\\n")
	builder.WriteString("  -binary ./bin/w2x -whistle-package \"$(npm root -g)/whistle\" \\\n")
	builder.WriteString("  -out /tmp/checkpoint5-smoke.json -md /tmp/checkpoint5-smoke.md\n\n")
	builder.WriteString("# 只输出场景骨架（不启动进程；用于审查报告形状）\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/checkpoint5 -plan \\\n")
	builder.WriteString("  -out docs/notes/benchmarks/checkpoint5-pending.json \\\n")
	builder.WriteString("  -md  docs/notes/benchmarks/checkpoint5.md\n")
	builder.WriteString("```\n\n")
	builder.WriteString("也可以只跑部分场景：`-scenarios background-only,search-cache-3000`，或环境变量\n")
	builder.WriteString("`W2X_BENCH_SCENARIOS` / `W2X_BENCH_SMOKE=1` / `W2X_BENCH_DURATION=5m`（缩短 soak）/\n")
	builder.WriteString("`W2X_BENCH_C5_SEARCH_RUNS` / `W2X_BENCH_C5_DETAIL_RUNS` / `W2X_BENCH_C5_SOAK_DURATION` /\n")
	builder.WriteString("`W2X_BENCH_C5_SOAK_CYCLE` / `W2X_BENCH_C5_SOAK_SAMPLE_INTERVAL` / `W2X_BENCH_C5_RECORDS` /\n")
	builder.WriteString("`W2X_BENCH_C5_BODY_REGEX_BYTES` / `W2X_BENCH_C5_LARGE_BODY_BYTES` / `W2X_BENCH_C5_CHECKPOINT4`。\n\n")

	builder.WriteString("## 宿主机前置\n\n")
	builder.WriteString("- 已构建的 `bin/w2x`（`make build`），以及能解析到 Node 的 `PATH`（或 `-node`）。\n")
	builder.WriteString("- 一个本机 Whistle 2.10.9 包目录（例如 `npm root -g` 下的 `whistle`）；harness 会把它复制到" +
		"临时目录并插桩，不修改原目录。\n")
	builder.WriteString("- `/bin/ps` 可执行；darwin 上 FD 采样还需要 `lsof`（Linux 读 `/proc/<pid>/fd`）。\n")
	builder.WriteString("- `/bin/ps` 不可用或 Whistle 起不来时 harness 直接失败：模板与骨架不是测量结果。\n")
	builder.WriteString("- 不需要也不应该使用用户自己的 w2x Session：harness 只用临时 HOME/WHISTLE_PATH。\n\n")

	builder.WriteString("## 实现位置\n\n")
	builder.WriteString("- 指标、判定口径、场景展开、报告 schema 与 Markdown 在 `internal/benchmarks/checkpoint4` 的\n")
	builder.WriteString("  `checkpoint5_*.go`（包名仍是 `checkpoint4`，复用该包已有的隔离环境、Whistle 副本插桩、\n")
	builder.WriteString("  进程表/`session stats` 采样、Session 生命周期与 kill 收尾、报告原子写），它们的单测进入 `make check`。\n")
	builder.WriteString("- 真实编排（`session new`/`session kill`/`traffic search`/`traffic detail`/`traffic wait`/`ps`/\n")
	builder.WriteString("  `lsof`/本机 fixture）在同包的 `checkpoint5_run_unix.go`（`//go:build unix && benchmark`），\n")
	builder.WriteString("  只由 `scripts/benchmark/checkpoint5` 入口调用；`make check` 既不编译也不执行这些编排文件。\n")
	builder.WriteString("- 选择“同包新文件 + 独立入口/报告”而不是新建包：新建包要么复制约一千行编排，要么先把检查点 4 的\n")
	builder.WriteString("  `runner`/`collector` 抽成公共包并重改已交付代码；两者都不属于本工作包应有的风险。\n\n")

	builder.WriteString("## 口径\n\n")
	builder.WriteString("- Whistle CPU% = 主进程累计 CPU 时间差 / 首末两次 `ps` 采样之间的实际时长，单核满载 100%" +
		"（与 `benchmarks/RESULTS.md`、get-data 契约 §15.7 的 C7 同口径）。\n")
	builder.WriteString("- Whistle/wait 的 RSS 与 FD 是采样最大值，不是连续监测的峰值；FD 取不到时是 null，不是 0。\n")
	builder.WriteString("- search/detail 延迟 = CLI 进程启动到退出的实际耗时（含进程启动、Whistle 读取、投影与 JSON 输出），" +
		"p50/p95 用 nearest-rank。它不是产品 SLA，也不是 proxy-only 延迟。\n")
	builder.WriteString("- `readBytes`/`scannedCount`/`matchedCount`/`returnedCount` 直接取每次 search 的 summary；" +
		"`readBytes` 是从 Whistle 读到的 JSON 实体字节数，不含被页大小折半丢弃的尝试。\n")
	builder.WriteString("- body 正则场景的每条请求正文是 Whistle 请求正文保留上限 1 MiB 减 1 KiB；search 的总预算是 5s，用尽时报告" +
		"`FILTER_EVALUATION_TIMEOUT`（operational，exit 1），`timeoutRuns` 计数并保留该次运行。\n")
	builder.WriteString("- soak 每轮 = 启动 wait → 交付 1 个目标 → SIGTERM 取消；每轮记录 ready/交付/退出/状态文件删除，" +
		"按采样间隔记录 Whistle 与 wait 的 RSS/FD、观察者状态文件里的 goroutine 数，以及同期的 `session stats`。\n")
	builder.WriteString("- soak 平稳性判定口径：" + strings.Join(checkpoint5StabilityCriteria(), " ") + "\n")
	builder.WriteString("- 机器负载（load average）在场景内每 5s 采样一次，起止值与最大值见 JSON。\n\n")

	builder.WriteString("## 环境\n\n")
	builder.WriteString("| 项 | 值 |\n| --- | --- |\n")
	builder.WriteString("| platform | " + fallback(report.Environment.Platform, "—") + " |\n")
	builder.WriteString("| Go | " + fallback(report.Environment.GoVersion, "—") + " |\n")
	builder.WriteString("| Node | " + fallback(report.Environment.NodeVersion, "—") + " |\n")
	builder.WriteString("| Whistle | " + fallback(report.Environment.WhistleVersion, "—") + " |\n")
	builder.WriteString("| w2x | " + fallback(report.Environment.W2XVersion, "—") + " |\n")
	builder.WriteString("| 噪声（最大速率） | " + noiseText(report.Parameters.NoiseRatePerSecond) + " |\n")
	builder.WriteString("| search/detail 重复次数 | " + fmt.Sprintf("%d / %d", report.Parameters.SearchRuns, report.Parameters.DetailRuns) + " |\n")
	builder.WriteString("| soak | " + soakScopeText(report.Parameters) + " |\n")
	builder.WriteString("| 正文大小（body 正则 / detail 大正文） | " +
		bytesIntText(report.Parameters.BodyRegexBytes) + " / " + bytesIntText(report.Parameters.LargeBodyBytes) + " |\n")
	builder.WriteString("| 场景筛选 | " + listText(report.Parameters.ScenarioFilter) + " |\n")
	builder.WriteString("| 检查点 4 对照 | " + fallback(report.Parameters.Checkpoint4Report, "—") + " |\n")
	builder.WriteString("| load average（起） | " + loadText(report.Environment.LoadAverage.Start) + " |\n")
	builder.WriteString("| load average（止） | " + loadText(report.Environment.LoadAverage.End) + " |\n")
	if report.Status == StatusTemplate {
		builder.WriteString("\n> 模板中的 platform/Go 只是生成模板的机器；Whistle/Node/w2x 与负载在真实运行前为空。\n")
	}
	builder.WriteString("\n")

	builder.WriteString("## 结果\n\n")
	builder.WriteString("### 背景流量（无 wait）\n\n")
	builder.WriteString(backgroundOnlyTable(report))
	builder.WriteString("\n### 与检查点 4 的对照\n\n")
	builder.WriteString(comparisonSection(report))
	builder.WriteString("\n### search 延迟与读取量\n\n")
	builder.WriteString(searchResultsTable(report))
	builder.WriteString("\n### detail 延迟\n\n")
	builder.WriteString(detailResultsTable(report))
	builder.WriteString("\n### soak\n\n")
	builder.WriteString(soakSection(report))

	builder.WriteString("## 场景详情\n\n")
	for _, scenario := range report.Scenarios {
		builder.WriteString("### " + scenario.ID + " — " + scenario.Title + "\n\n")
		builder.WriteString("- 配置：" + scenario.Description + "\n")
		builder.WriteString("- 期望：" + scenario.Expected + "\n")
		builder.WriteString("- reqCacheSize：" + fmt.Sprintf("%d", scenario.RequestCacheSize) + "\n")
		builder.WriteString("- 场景耗时：" + durationText(float64(scenario.DurationMs)/1000) + "\n")
		builder.WriteString("- 状态：" + scenario.Status)
		if scenario.Reason != "" {
			builder.WriteString("（" + scenario.Reason + "）")
		}
		builder.WriteString("\n")
		if !scenario.Measured {
			builder.WriteString("- 未进入测量阶段：指标与计数不适用（不是测得 0）。\n\n")
			continue
		}
		if scenario.Seed.TargetRecords > 0 {
			builder.WriteString("- 灌数据：目标 " + fmt.Sprintf("%d", scenario.Seed.TargetRecords) +
				" 条，实际发出 " + fmt.Sprintf("%d", scenario.Seed.Sent) +
				"，失败 " + fmt.Sprintf("%d", scenario.Seed.Errors) +
				"，后端收到 " + fmt.Sprintf("%d", scenario.Seed.BackendRequests) +
				"，正文 " + bytesIntText(scenario.Seed.BodyBytes) +
				"，耗时 " + durationText(float64(scenario.Seed.DurationMs)/1000) + "\n")
			if scenario.Seed.Note != "" {
				builder.WriteString("- 灌数据说明：" + scenario.Seed.Note + "\n")
			}
		}
		builder.WriteString("- 背景噪声：目标 " + fmt.Sprintf("%.1f", scenario.Noise.RatePerSecond) + "/s，实际 " +
			fmt.Sprintf("%d", scenario.Noise.Requests) + "，错误 " + fmt.Sprintf("%d", scenario.Noise.Errors) +
			"，后端收到 " + fmt.Sprintf("%d", scenario.Noise.BackendRequests) + "\n")
		builder.WriteString("- session stats 采样：" + statsSamplesText(scenario.SessionStats) + "\n")
		builder.WriteString("- get-data（Whistle 侧）：" + intText(scenario.GetData.WhistleSideDelta) +
			"；观察者自报 polls：" + intText(scenario.GetData.ObserverPolls) +
			"；未归因差额：" + int64PtrText(scenario.GetData.Unattributed) + "\n")
		if len(scenario.Errors) > 0 {
			builder.WriteString("- 错误：" + strings.Join(scenario.Errors, "；") + "\n")
		}
		for _, finding := range scenario.Findings {
			builder.WriteString("- 发现：" + finding.Title + " — " + finding.Detail + "（" + finding.Evidence + "）\n")
		}
		for _, search := range scenario.Searches {
			builder.WriteString("\n#### search " + search.Label + "\n\n")
			builder.WriteString("- 过滤式：`" + search.Filter + "`\n")
			builder.WriteString("- 期望下推：" + boolText(search.ExpectPushdown) + "；实际下推：" + boolPtrText(search.PushdownApplied) +
				"；原因/针：" + pushdownText(search.PushdownURL, search.PushdownReason) + "\n")
			builder.WriteString("- 运行：" + fmt.Sprintf("%d 次，成功 %d，失败 %d（其中超时 %d）",
				search.Runs, search.OKRuns, search.FailedRuns, search.TimeoutRuns) + "\n")
			builder.WriteString("- 延迟 p50/p95/max：" + latencyText(search.Latency) + "\n")
			builder.WriteString("- readBytes 中位/区间：" + int64PtrText(search.ReadBytesMedian) + " / " +
				int64PtrText(search.ReadBytesMin) + "–" + int64PtrText(search.ReadBytesMax) + "\n")
			builder.WriteString("- scannedCount/matched/returned 中位：" + intPtrText(search.ScannedCountMedian) + " / " +
				intPtrText(search.MatchedCountMedian) + " / " + intPtrText(search.ReturnedCountMedian) + "\n")
			if len(search.ErrorCodes) > 0 {
				builder.WriteString("- 错误码：" + listText(search.ErrorCodes) + "\n")
			}
		}
		for _, detail := range scenario.Details {
			builder.WriteString("\n#### detail " + detail.Label + "\n\n")
			builder.WriteString("- 路径：`" + detail.Path + "`；正文 " + bytesIntText(detail.BodyBytes) +
				"；trafficId：" + fallback(detail.TrafficID, "—") + "\n")
			builder.WriteString("- 运行：" + fmt.Sprintf("%d 次，成功 %d，失败 %d", detail.Runs, detail.OKRuns, detail.FailedRuns) + "\n")
			builder.WriteString("- 延迟 p50/p95/max：" + latencyText(detail.Latency) + "\n")
			if len(detail.ErrorCodes) > 0 {
				builder.WriteString("- 错误码：" + listText(detail.ErrorCodes) + "\n")
			}
		}
		if scenario.Soak != nil {
			builder.WriteString("\n#### soak\n\n")
			builder.WriteString("- 轮数：" + fmt.Sprintf("%d（交付 %d，被 SIGTERM 取消 %d，自然退出 %d，失败 %d）",
				scenario.Soak.Cycles, scenario.Soak.DeliveredCycles, scenario.Soak.CancelledCycles,
				scenario.Soak.NaturalExitCycles, scenario.Soak.CycleFailures) + "\n")
			if len(scenario.Soak.FailureSamples) > 0 {
				builder.WriteString("- 失败样本：" + strings.Join(scenario.Soak.FailureSamples, "；") + "\n")
			}
			builder.WriteString("- 平稳性结论：" + soakVerdictText(scenario.Soak.Stability.Verdict) + "\n")
			for _, noteLine := range scenario.Soak.Stability.Notes {
				builder.WriteString("- " + noteLine + "\n")
			}
		}
		builder.WriteString("\n")
	}

	builder.WriteString("## 不变量（硬门槛）\n\n")
	builder.WriteString("| 不变量 | 状态 | 证据 |\n| --- | --- | --- |\n")
	for _, invariant := range report.Invariants {
		builder.WriteString("| " + invariant.ID + " | " + invariant.Status + " | " + invariant.Evidence + " |\n")
	}
	if len(report.Invariants) == 0 {
		builder.WriteString("| — | not-run | 未运行 |\n")
	}
	builder.WriteString("\n")

	builder.WriteString("## 发现\n\n")
	if len(report.Findings) == 0 {
		builder.WriteString("本轮没有记录到需要单独立项的性能缺陷。发现只记录事实，不在 harness 里顺手优化。\n\n")
	} else {
		for _, finding := range report.Findings {
			builder.WriteString("- **" + finding.Title + "**：" + finding.Detail + "（" + finding.Evidence + "）\n")
		}
		builder.WriteString("\n")
	}

	builder.WriteString("## 限制\n\n")
	for _, limitation := range report.Limitations {
		builder.WriteString("- " + limitation + "\n")
	}
	if report.Error != "" {
		builder.WriteString("\n## 运行错误\n\n" + report.Error + "\n")
	}
	return []byte(builder.String())
}

// backgroundOnlyTable 渲染 background-only 场景那一行。
func backgroundOnlyTable(report Checkpoint5Report) string {
	var builder strings.Builder
	builder.WriteString("| 场景 | Whistle CPU% | Whistle RSS max | 噪声 (req/s) | 说明 |\n")
	builder.WriteString("| --- | ---: | ---: | ---: | --- |\n")
	var background *Checkpoint5ScenarioReport
	for index := range report.Scenarios {
		if report.Scenarios[index].ID == Scenario5BackgroundOnly {
			background = &report.Scenarios[index]
		}
	}
	if background == nil || !background.Measured {
		builder.WriteString("| background-only | — | — | — | 本次没有测到 |\n")
		return builder.String()
	}
	builder.WriteString("| background-only | " + percentText(background.Whistle.CPUPercentOneCore) + " | " +
		bytesText(background.Whistle.RSSSampleMaxBytes) + " | " +
		fmt.Sprintf("%.1f", background.Noise.RatePerSecond) + " | 与检查点 4 url-pushdown 同速率/方法/路径前缀 |\n")
	return builder.String()
}

// comparisonSection 渲染与检查点 4 的对照与 wait 份额。
func comparisonSection(report Checkpoint5Report) string {
	var builder strings.Builder
	builder.WriteString("| 检查点 4 场景 | Whistle CPU% | Whistle RSS max | 噪声 (req/s) | 口径说明 |\n")
	builder.WriteString("| --- | ---: | ---: | ---: | --- |\n")
	for _, row := range report.Comparison.Rows {
		builder.WriteString("| " + row.Scenario + " | " + percentText(row.WhistleCPUPercent) + " | " +
			bytesText(row.WhistleRSSBytes) + " | " + fmt.Sprintf("%.1f", row.NoisePerSecond) + " | " +
			fallback(row.Note, "—") + " |\n")
	}
	if len(report.Comparison.Rows) == 0 {
		builder.WriteString("| — | — | — | — | 本次没有可用的检查点 4 报告 |\n")
	}
	builder.WriteString("\n")
	switch {
	case report.Comparison.WaitSharePercent != nil:
		builder.WriteString("**一个 wait 自身的 Whistle CPU 份额**：" +
			fmt.Sprintf("%+.2f 个百分点", *report.Comparison.WaitSharePercent) + "（" +
			report.Comparison.Note + "）。\n")
	case report.Comparison.Note != "":
		builder.WriteString("**wait 份额**：—（" + report.Comparison.Note + "）。\n")
	default:
		builder.WriteString("**wait 份额**：—（缺少对照数据）。\n")
	}
	builder.WriteString("\n> 对照用的是检查点 4 上一次运行的数值，不是同一次运行：宿主负载、GC 状态与页面缓存都可能不同，" +
		"差值只能当作量级参考。\n")
	return builder.String()
}

// searchResultsTable 渲染全部 search 用例（含 body 正则用例）。
func searchResultsTable(report Checkpoint5Report) string {
	var builder strings.Builder
	builder.WriteString("| 场景 | 用例 | 期望下推 | 下推 | runs | p50/p95/max (ms) | readBytes 中位 | scannedCount 中位 | matched 中位 | 超时 |\n")
	builder.WriteString("| --- | --- | --- | --- | ---: | --- | ---: | ---: | ---: | ---: |\n")
	rows := 0
	for _, scenario := range report.Scenarios {
		if len(scenario.Searches) == 0 {
			continue
		}
		for _, search := range scenario.Searches {
			rows++
			if !scenario.Measured {
				builder.WriteString("| " + scenario.ID + " | " + search.Label + " | " + boolText(search.ExpectPushdown) +
					" | — | — | — | — | — | — | — |\n")
				continue
			}
			builder.WriteString("| " + scenario.ID + " | " + search.Label + " | " + boolText(search.ExpectPushdown) +
				" | " + boolPtrText(search.PushdownApplied) + " | " +
				fmt.Sprintf("%d", search.Runs) + " | " + latencyText(search.Latency) + " | " +
				int64PtrText(search.ReadBytesMedian) + " | " + intPtrText(search.ScannedCountMedian) + " | " +
				intPtrText(search.MatchedCountMedian) + " | " + fmt.Sprintf("%d", search.TimeoutRuns) + " |\n")
		}
	}
	if rows == 0 {
		builder.WriteString("| — | — | — | — | — | — | — | — | — | — |\n")
	}
	if report.Status == StatusTemplate {
		builder.WriteString("\n> 模板模式：没有运行 search，所有数值列是“—”。\n")
	}
	builder.WriteString("\n> body 正则用例（`body-regex-scan`）与子串对照（`body-substring-control`）读取同样的字节；" +
		"两者的耗时差近似正则求值成本。超时列是 `FILTER_EVALUATION_TIMEOUT` 的次数，不是失败门槛。\n")
	return builder.String()
}

// detailResultsTable 渲染全部 detail 用例。
func detailResultsTable(report Checkpoint5Report) string {
	var builder strings.Builder
	builder.WriteString("| 场景 | 用例 | 正文 | runs | p50/p95/max (ms) | 错误码 |\n")
	builder.WriteString("| --- | --- | ---: | ---: | --- | --- |\n")
	rows := 0
	for _, scenario := range report.Scenarios {
		for _, detail := range scenario.Details {
			rows++
			if !scenario.Measured {
				builder.WriteString("| " + scenario.ID + " | " + detail.Label + " | " + bytesIntText(detail.BodyBytes) +
					" | — | — | — |\n")
				continue
			}
			builder.WriteString("| " + scenario.ID + " | " + detail.Label + " | " + bytesIntText(detail.BodyBytes) +
				" | " + fmt.Sprintf("%d", detail.Runs) + " | " + latencyText(detail.Latency) + " | " +
				listText(detail.ErrorCodes) + " |\n")
		}
	}
	if rows == 0 {
		builder.WriteString("| — | — | — | — | — | — |\n")
	}
	return builder.String()
}

// soakSection 渲染 soak 结论、指标走势与采样表。
func soakSection(report Checkpoint5Report) string {
	var builder strings.Builder
	var soak *Checkpoint5SoakReport
	measured := false
	for index := range report.Scenarios {
		if report.Scenarios[index].Soak != nil {
			soak = report.Scenarios[index].Soak
			measured = report.Scenarios[index].Measured
			break
		}
	}
	if soak == nil {
		builder.WriteString("本次运行没有选择 soak 场景。\n")
		return builder.String()
	}
	if !measured {
		// 模板/未测量：不能把 0 轮、0 采样写成“测得 0”。
		builder.WriteString("本次没有测到 soak（模板或场景未进入测量阶段）。\n\n")
		builder.WriteString("判定口径：" + strings.Join(soak.Stability.Criteria, " ") + "\n\n")
		return builder.String()
	}
	builder.WriteString("轮次：" + fmt.Sprintf("%d（交付 %d，被 SIGTERM 取消 %d，自然退出 %d，失败 %d）",
		soak.Cycles, soak.DeliveredCycles, soak.CancelledCycles, soak.NaturalExitCycles, soak.CycleFailures) + "\n\n")
	builder.WriteString("结论：" + soakVerdictText(soak.Stability.Verdict) + "（只报告，不设门槛）\n\n")
	builder.WriteString("| 指标 | 采样数 | 首段中位 | 末段中位 | 变化 | 分类 |\n")
	builder.WriteString("| --- | ---: | ---: | ---: | ---: | --- |\n")
	for _, metric := range soak.Stability.Metrics {
		builder.WriteString("| " + metric.Metric + " | " + fmt.Sprintf("%d", metric.Samples) + " | " +
			floatPtrText(metric.FirstMedian) + " | " + floatPtrText(metric.LastMedian) + " | " +
			percentPtrText(metric.ChangePercent) + " | " + metric.Classification)
		if metric.Note != "" {
			builder.WriteString("（" + metric.Note + "）")
		}
		builder.WriteString(" |\n")
	}
	if len(soak.Stability.Metrics) == 0 {
		builder.WriteString("| — | — | — | — | — | — |\n")
	}
	builder.WriteString("\n判定口径：" + strings.Join(soak.Stability.Criteria, " ") + "\n\n")
	for _, noteLine := range soak.Stability.Notes {
		builder.WriteString("- " + noteLine + "\n")
	}
	if len(soak.Stability.Notes) > 0 {
		builder.WriteString("\n")
	}
	if len(soak.Samples) > 0 {
		builder.WriteString("| 采样 | 经过 | Whistle RSS | Whistle FD | wait RSS | wait FD | wait goroutines | stats |\n")
		builder.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
		for index, sample := range soak.Samples {
			stats := "ok"
			if !sample.StatsOK {
				stats = "失败：" + fallback(sample.StatsError, "—")
			}
			builder.WriteString("| " + fmt.Sprintf("%d", index+1) + " | " +
				fmt.Sprintf("%.0fs", sample.ElapsedSeconds) + " | " +
				int64PtrText(sample.WhistleRSSBytes) + " | " + intPtrText(sample.WhistleFDs) + " | " +
				int64PtrText(sample.WaitRSSBytes) + " | " + intPtrText(sample.WaitFDs) + " | " +
				intPtrText(sample.WaitGoroutines) + " | " + stats + " |\n")
		}
		builder.WriteString("\n")
	}
	if len(soak.FailureSamples) > 0 {
		builder.WriteString("失败轮次样本：\n\n")
		for _, sample := range soak.FailureSamples {
			builder.WriteString("- " + sample + "\n")
		}
		builder.WriteString("\n")
	}
	return builder.String()
}

// soakScopeText 渲染 soak 规模。
func soakScopeText(parameters Checkpoint5Parameters) string {
	if parameters.SoakDurationSeconds <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.0fs 总时长 / %.0fs 轮间隔 / %.0fs 采样间隔",
		parameters.SoakDurationSeconds, parameters.SoakCycleSeconds, parameters.SoakSampleIntervalSeconds)
}

// soakVerdictText 把平稳性结论渲染成中文。
func soakVerdictText(verdict string) string {
	switch verdict {
	case "stable":
		return "stable（所有指标 flat）"
	case "mild-change":
		return "mild-change（只有 10%–25% 的变化）"
	case "drifting":
		return "drifting（至少一个指标变化超过 25%）"
	case "cycle-failures":
		return "cycle-failures（存在失败的 wait 轮次）"
	case "inconclusive":
		return "inconclusive（样本不足或首段中位为 0）"
	case "no-samples":
		return "no-samples（没有资源采样）"
	default:
		return fallback(verdict, "—")
	}
}

// pushdownText 渲染下推针或原因。
func pushdownText(url, reason string) string {
	if url != "" {
		return "`" + url + "`"
	}
	return fallback(reason, "—")
}

// boolPtrText 渲染可空布尔。
func boolPtrText(value *bool) string {
	if value == nil {
		return "—"
	}
	return boolText(*value)
}

// floatPtrText 渲染可空浮点（保留两位小数）。
func floatPtrText(value *float64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%.2f", *value)
}

// percentPtrText 渲染可空百分比（带符号）。
func percentPtrText(value *float64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%+.2f%%", *value)
}

// bytesIntText 渲染字节数（整型输入）。
func bytesIntText(value int) string {
	if value <= 0 {
		return "—"
	}
	return fmt.Sprintf("%d B", value)
}
