package checkpoint4

// 本文件把采集正确性报告渲染成 Markdown。
//
// 模板与真实运行走同一个渲染器：模板里 `—` 表示未测量（不是测得 0），场景状态与差异数量直接来自
// JSON 报告，不手写第二份结论。宿主机完整运行会用同一条 `-md` 路径覆盖模板。

import (
	"fmt"
	"strings"
)

// MarshalCorrectnessMarkdown 渲染报告。返回的字节已经包含末尾换行。
func MarshalCorrectnessMarkdown(report CorrectnessReport) []byte {
	var builder strings.Builder
	builder.WriteString("# 采集正确性 harness 报告（检查点 5 / WP9）\n\n")
	fmt.Fprintf(&builder, "- 状态：%s\n", correctnessReportStatusText(report.Status))
	started := correctnessFallback(report.StartedAt, "—")
	finished := correctnessFallback(report.FinishedAt, "—")
	fmt.Fprintf(&builder, "- 运行区间：%s 至 %s\n", started, finished)
	fmt.Fprintf(&builder, "- 原始数据：同目录的 `correctness-%s.json`（`-plan` 的骨架是 `correctness-pending.json`）\n",
		correctnessDateFromStart(report.StartedAt))
	builder.WriteString("- 结论边界：任何对账不一致都让 harness 失败；契约写明的合法差异必须出现在下面的预期差异表里。\n")
	builder.WriteString("- 本文件由 `go run -tags benchmark ./scripts/benchmark/correctness -plan` 生成模板；" +
		"表中的 `—` 表示未测量，不是测得 0。\n\n")

	writeCorrectnessHowTo(&builder)
	writeCorrectnessEnvironment(&builder, report)
	writeCorrectnessCoverage(&builder, report)
	writeCorrectnessSemantics(&builder, report)
	writeCorrectnessExpectedDifferences(&builder, report)
	writeCorrectnessResults(&builder, report)
	writeCorrectnessInvariants(&builder, report)
	writeCorrectnessFindings(&builder, report)
	writeCorrectnessOpenQuestions(&builder, report)
	writeCorrectnessLimitations(&builder, report)
	return []byte(builder.String())
}

// correctnessReportStatusText 渲染报告状态。
func correctnessReportStatusText(status string) string {
	switch status {
	case StatusFull:
		return "完整运行（full）"
	case StatusSmoke:
		return "冒烟（smoke，只验证 harness，不出结论）"
	case StatusTemplate:
		return "模板（template，尚未在宿主机运行真实 Whistle）"
	default:
		return correctnessFallback(status, "—")
	}
}

// correctnessDateFromStart 从开始时刻取日期，取不到时用占位符。
func correctnessDateFromStart(value string) string {
	if len(value) >= 10 {
		return value[:10]
	}
	return "<日期>"
}

// correctnessFallback 返回非空文本或占位符。
func correctnessFallback(value, placeholder string) string {
	if strings.TrimSpace(value) == "" {
		return placeholder
	}
	return value
}

// writeCorrectnessHowTo 写运行方式。
func writeCorrectnessHowTo(builder *strings.Builder) {
	builder.WriteString("## 怎么跑\n\n")
	builder.WriteString("```bash\n")
	builder.WriteString("# 宿主机完整运行（search 三种并发各 400 条 + 清理 2000 条 + 3 个 wait + detail/replay 抽样）\n")
	builder.WriteString("make build\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/correctness \\\n")
	builder.WriteString("  -binary ./bin/w2x \\\n")
	builder.WriteString("  -whistle-package \"$(npm root -g)/whistle\" \\\n")
	builder.WriteString("  -out docs/notes/benchmarks/correctness-$(date +%F).json \\\n")
	builder.WriteString("  -md  docs/notes/benchmarks/correctness.md\n\n")
	builder.WriteString("# 冒烟（一条命令，只验证 harness 自身；清理场景仍需跨过 1800 条门槛）\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/correctness -smoke \\\n")
	builder.WriteString("  -binary ./bin/w2x -whistle-package \"$(npm root -g)/whistle\" \\\n")
	builder.WriteString("  -out /tmp/correctness-smoke.json -md /tmp/correctness-smoke.md\n\n")
	builder.WriteString("# 只输出报告骨架（不启动进程；用于审查报告形状）\n")
	builder.WriteString("go run -tags benchmark ./scripts/benchmark/correctness -plan \\\n")
	builder.WriteString("  -out docs/notes/benchmarks/correctness-pending.json \\\n")
	builder.WriteString("  -md  docs/notes/benchmarks/correctness.md\n")
	builder.WriteString("```\n\n")
	builder.WriteString("只跑部分场景：`-scenarios search-fidelity,wait-accuracy`；环境变量：`W2X_BENCH_SCENARIOS`、")
	builder.WriteString("`W2X_BENCH_SMOKE=1`、`W2X_BENCH_CORR_RECORDS`（每个并发档位条数）、")
	builder.WriteString("`W2X_BENCH_CORR_CONCURRENCY`（逗号分隔）、`W2X_BENCH_CORR_CLEANUP_RECORDS`、")
	builder.WriteString("`W2X_BENCH_CORR_NOISE_RATE`、`W2X_BENCH_CORR_WAIT_TIMEOUT`、`W2X_BENCH_CORR_CLEANUP_TIMEOUT`。\n\n")

	builder.WriteString("## 宿主机前置\n\n")
	builder.WriteString("- 已构建的 `bin/w2x`（`make build`），以及能解析到 Node 的 `PATH`（或 `-node`）。\n")
	builder.WriteString("- 一个本机 Whistle 2.10.9 包目录；harness 会复制到临时目录，不修改原目录。\n")
	builder.WriteString("- `/bin/ps` 可执行（Session 所有权证明与残留检查依赖它）。\n")
	builder.WriteString("- 只用临时 HOME/`WHISTLE_PATH`/workspace；不读写真实的 `~/.w2x`、`~/.WhistleAppData`，" +
		"不改设备代理与系统证书。\n\n")
}

// writeCorrectnessEnvironment 写环境与参数。
func writeCorrectnessEnvironment(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 环境与规模\n\n")
	builder.WriteString("| 项 | 值 |\n| --- | --- |\n")
	fmt.Fprintf(builder, "| platform | %s |\n", correctnessFallback(report.Environment.Platform, "—"))
	fmt.Fprintf(builder, "| Go | %s |\n", correctnessFallback(report.Environment.GoVersion, "—"))
	fmt.Fprintf(builder, "| Node | %s |\n", correctnessFallback(report.Environment.NodeVersion, "—"))
	fmt.Fprintf(builder, "| Whistle | %s |\n", correctnessFallback(report.Environment.WhistleVersion, "—"))
	fmt.Fprintf(builder, "| w2x | %s |\n", correctnessFallback(report.Environment.W2XVersion, "—"))
	fmt.Fprintf(builder, "| 并发档位 | %s |\n", correctnessInts(report.Parameters.Concurrency))
	fmt.Fprintf(builder, "| 每档批量请求数 | %s |\n", correctnessInt(report.Parameters.Records))
	fmt.Fprintf(builder, "| 清理场景请求数（reqCacheSize=%d） | %s |\n",
		report.Parameters.CleanupCacheSize, correctnessInt(report.Parameters.CleanupRecords))
	fmt.Fprintf(builder, "| wait 背景噪声 | %.1f/s |\n", report.Parameters.NoiseRatePerSecond)
	fmt.Fprintf(builder, "| 批量 search --limit | %s |\n", correctnessInt(report.Parameters.SearchLimit))
	fmt.Fprintf(builder, "| wait 超时 / ready / 清理等待 | %s / %s / %s |\n",
		correctnessDurationText(report.Parameters.WaitTimeoutMs),
		correctnessDurationText(report.Parameters.ReadyTimeoutMs),
		correctnessDurationText(report.Parameters.CleanupTimeoutMs))
	fmt.Fprintf(builder, "| 场景筛选 | %s |\n", correctnessList(report.Parameters.ScenarioFilter))
	fmt.Fprintf(builder, "| 根目录（仅保留时） | %s |\n", correctnessFallback(report.Parameters.Root, "—"))
	builder.WriteString("\n")
}

// writeCorrectnessCoverage 写覆盖矩阵。
func writeCorrectnessCoverage(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 覆盖矩阵\n\n")
	builder.WriteString("| 维度 | 取值 | 覆盖它的形状 | 证明方式 |\n| --- | --- | --- | --- |\n")
	for _, row := range report.Coverage {
		fmt.Fprintf(builder, "| %s | %s | %s | %s |\n", row.Dimension, row.Value,
			correctnessList(row.Shapes), row.Evidence)
	}
	builder.WriteString("\n")
}

// writeCorrectnessSemantics 写对账口径。
func writeCorrectnessSemantics(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 对账口径\n\n")
	builder.WriteString("- 账本在发送前构造：每条请求的唯一 ID 同时出现在 URL 路径与 query 里，过滤式用 `/w2xc/<ID>/` 精确命中。\n")
	builder.WriteString("- 每个场景先核对 fixture 实际收到的请求（方法、路径、query、账本设置的头、正文 sha256/长度），" +
		"再核对 w2x 记录；前者证明 harness 没发错，后者才归因到产品。\n")
	builder.WriteString("- search 完整性：按唯一 ID 的 search 必须恰好 1 条；批次 search 的 `matchedCount`、" +
		"`returnedCount`、`truncated` 与账本条数一致，且没有重复 trafficId 或账本外的 URL。\n")
	builder.WriteString("- detail 保真度：`--select summary url req.headers req.body res.headers res.body` 与账本逐字段比较；" +
		"正文比较 sha256 与字节长度，编码（utf8/base64）由已存字节的 UTF-8 校验决定。\n")
	builder.WriteString("- 清理与 coverage：先等强制截断的 tick 生效（整批 `matchedCount` 落到 `total-reqCacheSize` 以内且" +
		"连续两次轻量观察相同），再按每 100 条一个桶取回桶内全部条目；桶计数之和、桶条目数与整批 `matchedCount`" +
		"必须一致，保留量落在 `2N..total-reqCacheSize`、最新一个桶完整（都在按 `endTime` 老化的 2 分钟窗口打开之前），" +
		"summary 的 `matchedCount`/`returnedCount`/`truncated` 与实测一致，coverage 必须带 `no-eviction-ledger`。" +
		"按 `endTime` 老化会产生任意位置的缺口，因此不要求严格连续后缀；错位保留的记录会把 trafficId/state/" +
		"startedAt/endedAt 写进发现。\n")
	builder.WriteString("- wait：每个 wait 读到 ready 后才发目标；ready 之前放在同一批次前缀里的请求不得被交付；" +
		"交付的 trafficId 再用 detail 与账本比较内容。\n")
	builder.WriteString("- replay：可重放请求在 fixture 侧必须多出恰好一条到达，且方法/路径/query/账本头/正文 sha256 与原记录一致；" +
		"不可重放请求必须返回 `TRAFFIC_SOURCE_INCOMPLETE` + 具体 `details.reason`，且 fixture 没有新到达。\n")
	builder.WriteString("- 任何未在下面的预期差异表里声明的偏离都是硬门槛失败，报告会把 ID、字段、期望、实际全部列出；" +
		"每条差异还带观测时间与 1/5/15 分钟负载（CLI 失败取失败时刻，其它差异取对账组开始时刻），便于与宿主机日志对照。\n\n")
	_ = report
}

// writeCorrectnessExpectedDifferences 写预期差异表。
func writeCorrectnessExpectedDifferences(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 预期差异表\n\n")
	builder.WriteString("| ID | 形状 | 字段 | 期望 | 契约依据 | 状态 |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, row := range report.ExpectedDifferences {
		fmt.Fprintf(builder, "| %s | %s | %s | %s | %s | %s |\n",
			row.ID, row.Shape, row.Field, row.Expectation, row.Contract, row.Status)
	}
	builder.WriteString("\n`enforced` 的比较器实际执行；`not-covered` 是本轮语料没有触发、但已知道理的限制；" +
		"`uncertain` 只在契约未收敛时使用（本轮没有这种行，零长正文已按产品修复后的 empty + complete 要求）。\n\n")
}

// writeCorrectnessResults 写结果表与差异清单。
func writeCorrectnessResults(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 结果\n\n")
	builder.WriteString("| 场景 | 状态 | 发出 | fixture 收到 | 对账项 | 差异 | 已声明差异 |\n")
	builder.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, scenario := range report.Scenarios {
		compared := 0
		expectedDifferences := 0
		for _, check := range scenario.Checks {
			compared += check.Compared
			expectedDifferences += len(check.ExpectedDifferences)
		}
		fmt.Fprintf(builder, "| %s | %s | %s | %s | %s | %s | %s |\n",
			scenario.ID, scenario.Status, correctnessInt64(scenario.Sent),
			correctnessInt64(scenario.FixtureReceived), correctnessInt(compared),
			correctnessInt(len(scenario.Diffs)), correctnessInt(expectedDifferences))
	}
	builder.WriteString("\n")
	if len(report.Scenarios) == 0 {
		builder.WriteString("本轮没有选择任何场景。\n\n")
	}
	for _, scenario := range report.Scenarios {
		fmt.Fprintf(builder, "### %s — %s\n\n", scenario.ID, scenario.Title)
		fmt.Fprintf(builder, "- 状态：%s\n", scenario.Status)
		if scenario.Reason != "" {
			fmt.Fprintf(builder, "- 原因：%s\n", scenario.Reason)
		}
		fmt.Fprintf(builder, "- reqCacheSize：%d；耗时：%s\n", scenario.RequestCacheSize,
			correctnessDurationText(scenario.DurationMs))
		if scenario.Status == "skipped" {
			builder.WriteString("- 未进入对账阶段：发出/差异计数不适用（不是测得 0）。\n\n")
			continue
		}
		fmt.Fprintf(builder, "- 发出 %d 条；fixture 收到 %d 条（其中不属于账本的背景请求 %d 条）\n",
			scenario.Sent, scenario.FixtureReceived, scenario.FixtureUnknown)
		if len(scenario.Checks) > 0 {
			builder.WriteString("\n| 对账类型 | 标签 | 期望 | 比较 | 差异 | 已声明差异 |\n")
			builder.WriteString("| --- | --- | ---: | ---: | ---: | ---: |\n")
			for _, check := range scenario.Checks {
				fmt.Fprintf(builder, "| %s | %s | %d | %d | %d | %d |\n",
					check.Kind, correctnessFallback(check.Label, "—"), check.Expected, check.Compared,
					len(check.Diffs), len(check.ExpectedDifferences))
			}
		}
		if len(scenario.Diffs) == 0 {
			builder.WriteString("\n本场景没有对账差异。\n\n")
		} else {
			builder.WriteString("\n差异清单（硬门槛失败）：\n\n")
			builder.WriteString("| 场景 | ID / 标签 | trafficId | 字段 | 期望 | 实际 | 观测时间 | load (1/5/15) | 契约 |\n")
			builder.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
			for _, diff := range scenario.Diffs {
				label := diff.CaseID
				if label == "" {
					label = diff.Label
				}
				fmt.Fprintf(builder, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
					diff.Scenario, correctnessFallback(label, "—"),
					correctnessFallback(diff.TrafficID, "—"), diff.Field,
					correctnessMarkdownCell(diff.Expected), correctnessMarkdownCell(diff.Actual),
					correctnessFallback(diff.At, "—"), correctnessLoadAverageText(diff.LoadAverage),
					correctnessFallback(diff.Contract, "—"))
			}
			builder.WriteString("\n")
		}
	}
}

// writeCorrectnessInvariants 写不变量。
func writeCorrectnessInvariants(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 不变量（硬门槛）\n\n")
	builder.WriteString("| 不变量 | 状态 | 证据 |\n| --- | --- | --- |\n")
	for _, invariant := range report.Invariants {
		fmt.Fprintf(builder, "| %s | %s | %s |\n", invariant.ID, invariant.Status,
			correctnessMarkdownCell(invariant.Evidence))
	}
	builder.WriteString("\n")
}

// writeCorrectnessFindings 写发现。
func writeCorrectnessFindings(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 发现\n\n")
	if len(report.Findings) == 0 {
		builder.WriteString("本轮没有记录到只记录不修复的事实。\n\n")
		return
	}
	for _, finding := range report.Findings {
		fmt.Fprintf(builder, "- **%s**：%s（%s）\n", finding.Title, finding.Detail, finding.Evidence)
	}
	builder.WriteString("\n")
}

// writeCorrectnessOpenQuestions 写待宿主机确认。
//
// 零长正文的线上形状没有在契约里收敛：空 base64 是 empty（完整），body:false 会按必需正文判
// unavailable + body-missing（不完整）。这里把每种形态实际得到的 state/completeness 单列成表，
// 让协调者据此判断产品行为，而不是在比较器里替产品做决定。
func writeCorrectnessOpenQuestions(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 待宿主机确认\n\n")
	if len(report.OpenQuestions) == 0 {
		builder.WriteString("本轮没有未收敛的观察；`uncertain` 分支会在真实运行里写到这里。\n\n")
		return
	}
	builder.WriteString("以下事实按契约的多分支接受，不计入硬门槛；请确认产品行为是否符合预期。\n\n")
	for _, question := range report.OpenQuestions {
		fmt.Fprintf(builder, "### %s\n\n", question.ID)
		fmt.Fprintf(builder, "%s\n\n", question.Question)
		fmt.Fprintf(builder, "- 证据：%s\n", question.Evidence)
		fmt.Fprintf(builder, "- 契约：%s\n\n", question.Contract)
		if len(question.Branches) == 0 {
			continue
		}
		builder.WriteString("| 正文分支 | state | completeness | 次数 |\n")
		builder.WriteString("| --- | --- | --- | ---: |\n")
		for _, branch := range question.Branches {
			fmt.Fprintf(builder, "| %s | %s | %s | %d |\n",
				branch.Body, branch.State, correctnessMarkdownCell(branch.Completeness), branch.Count)
		}
		builder.WriteString("\n")
	}
}

// writeCorrectnessLimitations 写限制。
func writeCorrectnessLimitations(builder *strings.Builder, report CorrectnessReport) {
	builder.WriteString("## 限制\n\n")
	for _, limitation := range report.Limitations {
		fmt.Fprintf(builder, "- %s\n", limitation)
	}
	builder.WriteString("\n")
}

// correctnessLoadAverageText 渲染 1/5/15 分钟负载。
func correctnessLoadAverageText(load *[3]float64) string {
	if load == nil {
		return "—"
	}
	return fmt.Sprintf("%.2f / %.2f / %.2f", load[0], load[1], load[2])
}

// correctnessMarkdownCell 转义表格单元格里的竖线和换行。
func correctnessMarkdownCell(value string) string {
	replaced := strings.ReplaceAll(value, "|", "\\|")
	replaced = strings.ReplaceAll(replaced, "\n", " ")
	return correctnessFallback(replaced, "—")
}

// correctnessList 渲染列表。
func correctnessList(values []string) string {
	if len(values) == 0 {
		return "—"
	}
	return strings.Join(values, ", ")
}

// correctnessInts 渲染整数列表。
func correctnessInts(values []int) string {
	if len(values) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, fmt.Sprint(value))
	}
	return strings.Join(parts, ", ")
}

// correctnessInt 渲染整数，0 表示未运行（不是测得 0）。
func correctnessInt(value int) string {
	if value == 0 {
		return "—"
	}
	return fmt.Sprint(value)
}

// correctnessInt64 渲染 int64。
func correctnessInt64(value int64) string {
	if value == 0 {
		return "—"
	}
	return fmt.Sprint(value)
}

// correctnessDurationText 渲染毫秒时长。
func correctnessDurationText(milliseconds int64) string {
	if milliseconds <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.1fs", float64(milliseconds)/1000)
}
