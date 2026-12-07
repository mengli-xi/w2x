package checkpoint4

import (
	"fmt"
	"strings"
)

// MarshalMarkdown 把报告渲染成 `benchmarks/checkpoint4.md`。
//
// 报告模板与正式结果共用同一份渲染：template 模式下所有数值列显示“—”，正式运行写出实测值。
// 这样协调者在宿主机上只跑一条命令就能同时得到 JSON 与 Markdown，不需要手工誊抄数字。
func MarshalMarkdown(report Report) []byte {
	var builder strings.Builder
	builder.WriteString("# 检查点 4 `traffic wait` 性能报告\n\n")
	builder.WriteString("- 状态：" + reportStatusText(report.Status) + "\n")
	builder.WriteString("- 运行区间：" + fallback(report.StartedAt, "—") + " 至 " + fallback(report.FinishedAt, "—") + "\n")
	builder.WriteString("- 原始聚合数据：" + "同目录的 `checkpoint4-<日期>.json`\n")
	builder.WriteString("- 结论边界：数值只出报告，不设门槛（ADR 0019 R34）；" +
		"硬门槛只卡不变量。\n")
	if report.Status == StatusTemplate {
		builder.WriteString("- 本文件由 `go run -tags benchmark ./scripts/benchmark/checkpoint4 -plan` 生成，是报告模板；" +
			"表中的 `—` 表示未测量，不是测得 0。宿主机完整运行会用同一条 `-md` 路径覆盖它。\n")
	}
	builder.WriteString("\n")

	builder.WriteString("## 怎么跑\n\n")
	builder.WriteString("```bash\n")
	builder.WriteString("# 宿主机完整运行（每个场景按定义时长；cache-eviction 默认 120s）\n")
	builder.WriteString("make build\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/checkpoint4 \\\n")
	builder.WriteString("  -binary ./bin/w2x \\\n")
	builder.WriteString("  -whistle-package \"$(npm root -g)/whistle\" \\\n")
	builder.WriteString("  -out docs/notes/benchmarks/checkpoint4-$(date +%F).json \\\n")
	builder.WriteString("  -md  docs/notes/benchmarks/checkpoint4.md\n\n")
	builder.WriteString("# 冒烟（一条命令，8s/场景；只验证 harness 自身，不出性能结论）\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/checkpoint4 -smoke \\\n")
	builder.WriteString("  -binary ./bin/w2x -whistle-package \"$(npm root -g)/whistle\" \\\n")
	builder.WriteString("  -out /tmp/checkpoint4-smoke.json -md /tmp/checkpoint4-smoke.md\n\n")
	builder.WriteString("# 只输出场景骨架（不启动进程；用于审查报告形状）\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/checkpoint4 -plan \\\n")
	builder.WriteString("  -out docs/notes/benchmarks/checkpoint4-pending.json \\\n")
	builder.WriteString("  -md  docs/notes/benchmarks/checkpoint4.md\n")
	builder.WriteString("```\n\n")
	builder.WriteString("也可以只跑部分场景：`-scenarios idle-baseline,url-pushdown`，或环境变量\n")
	builder.WriteString("`W2X_BENCH_SCENARIOS` / `W2X_BENCH_DURATION=10s` / `W2X_BENCH_SMOKE=1`。\n\n")

	builder.WriteString("## 宿主机前置\n\n")
	builder.WriteString("- 已构建的 `bin/w2x`（`make build`），以及能解析到 Node 的 `PATH`（或 `-node`）。\n")
	builder.WriteString("- 一个本机 Whistle 2.10.9 包目录（例如 `npm root -g` 下的 `whistle`）；harness 会把它复制到" +
		"临时目录并插桩，不修改原目录。\n")
	builder.WriteString("- `/bin/ps` 可执行。宿主机的负载、GC 与后台进程会影响数值，报告会记录 load average。\n")
	builder.WriteString("- 不需要也不应该使用用户自己的 w2x Session：harness 只用临时 HOME/WHISTLE_PATH。\n\n")

	builder.WriteString("## 实现位置\n\n")
	builder.WriteString("- 指标、报告 schema、场景展开与不变量判定在 `internal/benchmarks/checkpoint4`，" +
		"它们的单测进入 `make check`。\n")
	builder.WriteString("- 真实进程编排（`session new`/`traffic wait`/`session stats`/`ps`/本机 fixture）" +
		"在同包的 Unix 文件里（`//go:build benchmark`），只由 `scripts/benchmark/checkpoint4` 入口调用；" +
		"`make check` 既不编译也不执行这些编排文件。\n")
	builder.WriteString("- 选这个分层而不是 `//go:build benchmark` 测试：纯判定能在离线单测里覆盖边界，" +
		"而基准本身需要真实 Whistle 与进程表，不应混进默认测试套件。\n\n")

	builder.WriteString("## 口径\n\n")
	builder.WriteString("- Whistle CPU% = 主进程累计 CPU 时间差 / 首末两次 `ps` 采样之间的实际时长，单核满载 100%" +
		"（与 `benchmarks/RESULTS.md`、get-data 契约 §15.7 的 C7 同口径）。\n")
	builder.WriteString("- Whistle RSS 是 `ps` 采样最大值，不是连续监测的峰值；wait 进程 RSS 同理。\n")
	builder.WriteString("- `session stats` 每个场景每 " +
		fmt.Sprintf("%dms", report.Parameters.StatsIntervalMs) +
		" 采一次，提供 Whistle CPU 窗口值与观察者计数；它不触达 Whistle 控制面。\n")
	builder.WriteString("- get-data 请求数来自**插桩的 Whistle 副本**：在 `biz/webui/cgi-bin/get-data.js` 外包一层" +
		"内存计数器，按 PID 每 250ms 原子写 `getdata-<pid>.json`；Whistle npm 主入口 `index.js` 在启动时 require" +
		" 该模块，因此空闲场景也能读到 0。该计数只用于本 harness，不是产品行为。\n")
	builder.WriteString("- 目标延迟 = 目标请求发出（`http.Client.Do` 之前）到 wait 输出该 traffic item 的时间；" +
		"通过 URL 里的一次性 token 关联，p50/p95 用 nearest-rank。\n")
	builder.WriteString("- 背景噪声是经 Session 代理发往本机 fixture 的请求；不访问外网。\n")
	builder.WriteString("- 机器负载（load average）在场景内每 5s 采样一次，起止值与最大值见 JSON。\n\n")

	builder.WriteString("## 环境\n\n")
	builder.WriteString("| 项 | 值 |\n| --- | --- |\n")
	builder.WriteString("| platform | " + fallback(report.Environment.Platform, "—") + " |\n")
	builder.WriteString("| Go | " + fallback(report.Environment.GoVersion, "—") + " |\n")
	builder.WriteString("| Node | " + fallback(report.Environment.NodeVersion, "—") + " |\n")
	builder.WriteString("| Whistle | " + fallback(report.Environment.WhistleVersion, "—") + " |\n")
	builder.WriteString("| w2x | " + fallback(report.Environment.W2XVersion, "—") + " |\n")
	builder.WriteString("| 时长/场景 | " + durationScopeText(report.Parameters.DurationSeconds) + " |\n")
	builder.WriteString("| 噪声（最大速率） | " + noiseText(report.Parameters.NoiseRatePerSecond) + " |\n")
	builder.WriteString("| 场景筛选 | " + listText(report.Parameters.ScenarioFilter) + " |\n")
	builder.WriteString("| load average（起） | " + loadText(report.Environment.LoadAverage.Start) + " |\n")
	builder.WriteString("| load average（止） | " + loadText(report.Environment.LoadAverage.End) + " |\n")
	if report.Status == StatusTemplate {
		builder.WriteString("\n> 模板中的 platform/Go 只是生成模板的机器；Whistle/Node/w2x 与负载在真实运行前为空。\n")
	}
	builder.WriteString("\n")

	builder.WriteString("## 结果\n\n")
	builder.WriteString("| 场景 | wait | Whistle CPU% | Whistle RSS max | wait CPU% | wait RSS max | polls | 读字节 | get-data | p50/p95/max (ms) | 状态 |\n")
	builder.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- | --- |\n")
	for _, scenario := range report.Scenarios {
		if len(scenario.Waits) == 0 {
			builder.WriteString(scenarioRow(scenario, nil))
		}
		for index := range scenario.Waits {
			builder.WriteString(scenarioRow(scenario, &scenario.Waits[index]))
		}
	}
	if len(report.Scenarios) == 0 {
		builder.WriteString("| — | — | — | — | — | — | — | — | — | — | 未运行 |\n")
	}
	builder.WriteString("\n")

	builder.WriteString("### 与 C7 基线对比\n\n")
	builder.WriteString("C7（get-data 契约 §15.7）的基线是**一个空闲观察者每 500ms 轮询**：Whistle 主进程 CPU 增量约\n")
	builder.WriteString("**0.38%–0.45% 单核**，每次响应约 1.8KB。它不是空闲 Whistle 的绝对成本，也不含背景流量；\n")
	builder.WriteString("因此下表的 idle-baseline 只用于给出本机同次运行的空闲底，比较 wait 场景时要先减去它。\n\n")
	builder.WriteString(idleComparison(report))
	builder.WriteString("\n")

	builder.WriteString("## 场景详情\n\n")
	for _, scenario := range report.Scenarios {
		builder.WriteString("### " + scenario.ID + " — " + scenario.Title + "\n\n")
		builder.WriteString("- 配置：" + scenario.Description + "\n")
		builder.WriteString("- 期望：" + scenario.Expected + "\n")
		builder.WriteString("- reqCacheSize：" + fmt.Sprintf("%d", scenario.RequestCacheSize) + "\n")
		builder.WriteString("- 测量窗口：" + durationText(float64(scenario.DurationMs)/1000) + "\n")
		builder.WriteString("- load average（起/止）：" + loadText(scenario.LoadAverage.Start) +
			" / " + loadText(scenario.LoadAverage.End) + "\n")
		builder.WriteString("- 状态：" + scenario.Status)
		if scenario.Reason != "" {
			builder.WriteString("（" + scenario.Reason + "）")
		}
		builder.WriteString("\n")
		if !scenario.Measured {
			builder.WriteString("- 未进入测量窗口：指标与计数不适用（不是测得 0）。\n\n")
			continue
		}
		builder.WriteString("- 噪声：目标 " + fmt.Sprintf("%.1f", scenario.Noise.RatePerSecond) + "/s，实际 " +
			fmt.Sprintf("%d", scenario.Noise.Requests) + "，错误 " + fmt.Sprintf("%d", scenario.Noise.Errors) +
			"，后端收到 " + fmt.Sprintf("%d", scenario.Noise.BackendRequests))
		if scenario.Noise.BodyBytes > 0 {
			builder.WriteString("，正文 " + fmt.Sprintf("%d", scenario.Noise.BodyBytes) + "B")
		}
		builder.WriteString("\n")
		builder.WriteString("- session stats 采样：" + statsSamplesText(scenario.SessionStats) + "\n")
		builder.WriteString("- get-data（Whistle 侧）：" + intText(scenario.GetData.WhistleSideDelta) +
			"；观察者自报 polls：" + intText(scenario.GetData.ObserverPolls) +
			"；未归因差额：" + int64PtrText(scenario.GetData.Unattributed) + "\n")
		builder.WriteString("- Session 创建/健康握手发生在测量窗口之前，不计入上面的 Whistle 侧 delta。\n")
		builder.WriteString("- coverage：" + listText(scenario.Coverage.ReasonCodes) +
			"；R31=" + fallback(scenario.Coverage.R31, "—") + "\n")
		if scenario.Coverage.Note != "" {
			builder.WriteString("- R31 依据：" + scenario.Coverage.Note + "\n")
		}
		if len(scenario.Errors) > 0 {
			builder.WriteString("- 错误：" + strings.Join(scenario.Errors, "；") + "\n")
		}
		if len(scenario.Findings) > 0 {
			for _, finding := range scenario.Findings {
				builder.WriteString("- 发现：" + finding.Title + " — " + finding.Detail + "（" + finding.Evidence + "）\n")
			}
		}
		builder.WriteString("\n")
		for _, wait := range scenario.Waits {
			builder.WriteString("#### wait " + wait.Label + "\n\n")
			builder.WriteString("- 过滤式：`" + wait.Filter + "`\n")
			builder.WriteString("- PID：" + fmt.Sprintf("%d", wait.PID) + "；ready：" + boolText(wait.Ready) +
				"；退出码：" + intPtrText(wait.ExitCode) + "；SIGTERM：" + boolText(wait.TerminatedByHarness) + "\n")
			builder.WriteString("- items：" + fmt.Sprintf("%d/%d", wait.Items, wait.ExpectedItems) +
				"；summary：" + summaryText(wait.Summary) + "\n")
			if wait.Error != nil {
				builder.WriteString("- 失败 end：" + wait.Error.Code + " " + wait.Error.Message + "\n")
			}
			builder.WriteString("- 延迟 p50/p95/max：" + latencyText(wait.Latency) + "\n")
			builder.WriteString("- 观察者计数：polls=" + counterText(wait.Counters) + "\n")
			builder.WriteString("- 状态文件已删除：" + boolText(wait.StateFileDeleted) + "\n\n")
		}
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

// waitLabelFor 返回结果表里该行对应的 wait 标签。
func waitLabelFor(wait *WaitReport) string {
	if wait == nil {
		return "—"
	}
	return wait.Label
}

// scenarioRow 渲染结果表的一行。
func scenarioRow(scenario ScenarioReport, wait *WaitReport) string {
	waitLabel := "—"
	waitCPU, waitRSS, polls, bytes, latency := "—", "—", "—", "—", "—"
	if !scenario.Measured {
		return "| " + scenario.ID + " | " + waitLabelFor(wait) + " | — | — | — | — | — | — | — | — | " + scenario.Status + " |\n"
	}
	if wait != nil {
		waitLabel = wait.Label
		waitCPU = percentText(wait.Process.CPUPercentOneCore)
		waitRSS = bytesText(wait.Process.RSSSampleMaxBytes)
		latency = latencyText(wait.Latency)
		if wait.Counters != nil {
			polls = fmt.Sprintf("%d", wait.Counters.Polls)
			bytes = fmt.Sprintf("%d", wait.Counters.BytesRead)
		}
	}
	return "| " + scenario.ID + " | " + waitLabel + " | " +
		percentText(scenario.Whistle.CPUPercentOneCore) + " | " +
		bytesText(scenario.Whistle.RSSSampleMaxBytes) + " | " +
		waitCPU + " | " + waitRSS + " | " + polls + " | " + bytes + " | " +
		intText(scenario.GetData.WhistleSideDelta) + " | " + latency + " | " +
		scenario.Status + " |\n"
}

// idleComparison 生成 C7 对比段。
func idleComparison(report Report) string {
	var idle, pushdown *ScenarioReport
	for index := range report.Scenarios {
		switch report.Scenarios[index].ID {
		case ScenarioIdleBaseline:
			idle = &report.Scenarios[index]
		case ScenarioURLPushdown:
			pushdown = &report.Scenarios[index]
		}
	}
	var builder strings.Builder
	builder.WriteString("| 场景 | Whistle CPU%（单核） | 与 C7 基线的关系 |\n| --- | ---: | --- |\n")
	if idle == nil || idle.Whistle.CPUPercentOneCore == nil {
		builder.WriteString("| idle-baseline | — | 本次没有测得 |\n")
	} else {
		builder.WriteString("| idle-baseline | " + percentText(idle.Whistle.CPUPercentOneCore) +
			" | 本机空闲底，不含观察者 |\n")
	}
	if pushdown == nil || pushdown.Whistle.CPUPercentOneCore == nil {
		builder.WriteString("| url-pushdown | — | 本次没有测得 |\n")
	} else {
		increment := ""
		if idle != nil && idle.Whistle.CPUPercentOneCore != nil {
			increment = fmt.Sprintf("%+.2f 个百分点（相对 idle-baseline）",
				*pushdown.Whistle.CPUPercentOneCore-*idle.Whistle.CPUPercentOneCore)
		}
		builder.WriteString("| url-pushdown | " + percentText(pushdown.Whistle.CPUPercentOneCore) +
			" | " + fallback(increment, "需要 idle-baseline 同次运行") +
			"；含 20 请求/s 背景流量，不能与纯空闲 C7 直接相减 |\n")
	}
	if idle == nil || idle.Whistle.CPUPercentOneCore == nil || pushdown == nil ||
		pushdown.Whistle.CPUPercentOneCore == nil {
		builder.WriteString("\n> 模板模式或缺少场景结果：C7 对比等待宿主机完整运行后自动生成。\n")
	}
	return builder.String()
}

// reportStatusText 把状态渲染成中文。
func reportStatusText(status string) string {
	switch status {
	case StatusFull:
		return "完整运行（full）"
	case StatusSmoke:
		return "冒烟运行（smoke，只验证 harness，不用于性能结论）"
	case StatusTemplate:
		return "模板（template，尚未在宿主机运行真实 Whistle）"
	default:
		return status
	}
}

// fallback 返回非空值或占位符。
func fallback(value, placeholder string) string {
	if strings.TrimSpace(value) == "" {
		return placeholder
	}
	return value
}

// intText 渲染整数，0 也显示 0（计数为 0 是有效事实）。
func intText(value int64) string { return fmt.Sprintf("%d", value) }

// intPtrText 渲染可空整数。
func intPtrText(value *int) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%d", *value)
}

// int64PtrText 渲染可空 int64。
func int64PtrText(value *int64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%d", *value)
}

// percentText 渲染百分比。
func percentText(value *float64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%.2f%%", *value)
}

// bytesText 渲染字节数。
func bytesText(value *int64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%d B", *value)
}

// durationText 渲染秒数。
func durationText(seconds float64) string {
	if seconds <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.0fs", seconds)
}

// durationScopeText 渲染“每场景时长”：0 表示按场景定义。
func durationScopeText(seconds float64) string {
	if seconds <= 0 {
		return "按场景定义（见结果表/场景详情）"
	}
	return durationText(seconds)
}

// noiseText 渲染噪声速率。
func noiseText(rate float64) string {
	if rate <= 0 {
		return "无"
	}
	return fmt.Sprintf("%.1f/s", rate)
}

// listText 渲染字符串列表。
func listText(values []string) string {
	if len(values) == 0 {
		return "—"
	}
	return strings.Join(values, ", ")
}

// loadText 渲染负载三元组。
func loadText(value *[3]float64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%.2f / %.2f / %.2f", value[0], value[1], value[2])
}

// boolText 渲染布尔值。
func boolText(value bool) string {
	if value {
		return "是"
	}
	return "否"
}

// statsSamplesText 渲染 `session stats` 采样的成功/失败/取消分布与失败原因。
//
// 失败与“被场景结束取消”必须分行写清：检查点 4 的报告曾把这两类混成一个失败计数，复核者无法
// 判断是命令缺陷还是 harness 自己的收尾。
func statsSamplesText(aggregate StatsAggregate) string {
	text := fmt.Sprintf("成功 %d，失败 %d", aggregate.Samples, aggregate.Failures)
	if len(aggregate.FailureReasons) > 0 {
		text += "（" + strings.Join(aggregate.FailureReasons, "；") + "）"
	}
	text += fmt.Sprintf("，被场景结束取消 %d", aggregate.Canceled)
	if aggregate.MaxCPUPercentOneCore != nil {
		text += "；窗口 CPU 最大值 " + percentText(aggregate.MaxCPUPercentOneCore)
	}
	return text
}

// summaryText 渲染 wait summary。
func summaryText(summary *SummaryReport) string {
	if summary == nil {
		return "—（没有 summary）"
	}
	return fmt.Sprintf("matched=%t reason=%s %d/%d waited=%dms pendingCandidates=%d pushedDown=%t",
		summary.Matched, summary.Reason, summary.MatchedCount, summary.RequestedCount,
		summary.WaitedMs, summary.PendingCandidateCount, summary.PushedDown)
}

// latencyText 渲染延迟分位。
func latencyText(latency LatencyReport) string {
	if latency.Count == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f / %.1f / %.1f (n=%d)",
		floatPtrValue(latency.P50Ms), floatPtrValue(latency.P95Ms), floatPtrValue(latency.MaxMs),
		latency.Count)
}

// counterText 渲染观察者计数。
func counterText(counters *ObserverCounters) string {
	if counters == nil {
		return "—"
	}
	return fmt.Sprintf("%d, bytes=%d, decode=%dms, eval=%dms",
		counters.Polls, counters.BytesRead, counters.DecodeMs, counters.EvalMs)
}

// floatPtrValue 返回指针值或 0。
func floatPtrValue(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}
