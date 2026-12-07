package traffic

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session/provision"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
	"w2x/internal/traffic/text"
	"w2x/internal/traffic/warnings"
)

// identityRetryHelp 说明准入只重读身份，不把 unknown 当作可用实例。
const identityRetryHelp = "\n\nRunning-session admission retries process identity timeout/io-failed reads up to 3 times " +
	"with 200 ms backoff, within the shared health deadline (at most 12.4 s per identity read). " +
	"Other unknown reasons are not retried; exhausted unknown still fails closed."

// searchCollection 是 `traffic search` 的 JSON 聚合策略。
//
// item 上限是 500 条 traffic 加一条必填 summary：summary 永远存在，所以聚合上限必须比 traffic
// 上限多 1，否则刚好的 500 条匹配会被判成 CLI_JSON_LIMIT_EXCEEDED。字节上限为 64 MiB；
// 超过它的 traffic items 会先被命令层降级为 projection-limit，见 runSearch。
var searchCollection = cli.CollectionPolicy{
	MaxItems:  SearchMaxItems,
	MaxBytes:  SearchMaxCollectionBytes,
	EmptyText: "No matching traffic.",
}

// searchRequest 是通过全部 usage 校验之后的 search 输入。
//
// compiled 为 nil 表示没有过滤表达式（匹配全部）：这种情况下不做求值，也不下推，避免为一个空
// 表达式伪造一条“可以下推但没下推”的诊断。
type searchRequest struct {
	compiled  *filter.Filter
	selection []projection.Field
	limit     int
}

// pushdown 返回本次下推事实。
func (r searchRequest) pushdown() filter.Pushdown {
	if r.compiled == nil {
		return filter.Pushdown{}
	}
	return r.compiled.Pushdown()
}

// searchDescriptor 是 `traffic search` 的稳定身份。
//
// 命令注册与正则专项统计共用这一份：统计记录里的 descriptor 必须与被执行的命令完全一致，写两遍
// 常量会让 dataVersion 升级后统计口径悄悄分叉。
var searchDescriptor = protocol.Descriptor{ID: "traffic.search", DataVersion: 2}

// SearchModule 返回 `traffic search` 命令。
func SearchModule(deps Deps) cli.Module {
	return cli.Module{
		Path:         []string{"traffic", "search"},
		Short:        "Search the traffic retained by the target session's Whistle cache",
		Descriptor:   searchDescriptor,
		Collection:   &searchCollection,
		MaxItemBytes: projection.DefaultItemBytes,
		Bind: func(cmd *cobra.Command) cli.Handler {
			var selectRaw []string
			var limitRaw string
			var round string
			cmd.Args = roundAwareArgs(cobra.MaximumNArgs(1))
			cmd.Flags().StringArrayVar(&selectRaw, "select", nil,
				"Traffic field to return (repeatable): "+selectHelp())
			cmd.Flags().StringVar(&limitRaw, "limit", "50", "Maximum matching traffic items to return (1..500)")
			// `--round` 只用于给出明确拒绝：注册它（而不是“未知选项”）才能让 Agent 看到这不是
			// 拼写错误，而是一个已移除的能力。
			cmd.Flags().StringVar(&round, "round", "", "Round ID (unsupported: Round traffic is not available)")
			cmd.Long = "Search the whole retained Whistle cache of the target session for matching traffic.\n\n" +
				"The command scans from the oldest cached record to the end of the cache and keeps only the " +
				"newest --limit matches, ordered by startedAt descending and trafficId descending on ties. " +
				"--limit limits the returned items, not the scan: a matching record that is older than the " +
				"current top-N only increases matchedCount and truncated. The filter is a traffic filter " +
				"expression; when no filter is given every record matches.\n\n" +
				"Non-regex m: patterns match HTTP method tokens (RFC 9110 tchar) exactly, case-insensitively (m:post, m:get,post). " +
				"Non-regex s: patterns match three-digit status codes (100..999) or Nxx ranges (N=1..9; x is case-insensitive), " +
				"e.g. s:500, s:5xx, s:500,502 or s:4xx,500. Comma-separated items are ORed; empty items and " +
				"whitespace are invalid, including in quoted patterns. Invalid forms return FILTER_SYNTAX_INVALID " +
				"(exit 2). Missing method/status is unknown. /regex/ patterns keep their regex semantics.\n\n" +
				"When the filter contains a URL or domain substring condition that is provably necessary, it " +
				"is pushed down to Whistle as `url=` so fewer bodies are transferred; w2x still evaluates " +
				"every candidate itself, so the result never depends on the pushdown. The summary reports " +
				"whether a pushdown happened, what it contained and why the filter could not be pushed down.\n\n" +
				"The command returns traffic items followed by exactly one summary item. Every item carries " +
				"the source reference and the record completeness; warnings aggregate the retained matches. " +
				"`--format text` renders the projected fields per item. Usage errors (--round, --limit, " +
				"--select and filter syntax) are reported before the session is admitted, and `--round` is " +
				"always rejected: the Go build keeps no Round traffic store." + identityRetryHelp
			cmd.Example = "  w2x traffic search '/api/login'\n" +
				"  w2x traffic search 'm:post && resB:/token/i' --limit 10 --select summary --select res.body\n" +
				"  w2x traffic search --select url --format ndjson"
			// rerunArgs 由 handler 在参数校验通过后填充：聚合超限的重跑建议必须带上同一次调用的
			// 过滤表达式与显式 flag，否则会变成另一条查询。
			var rerunArgs []string
			// stats 由 Terminal 在写任何输出之前建立：start 帧写失败时命令层不会再有别的机会建记录器，
			// 而这条命令仍然属于“带过滤式的一次执行”。
			var stats *regexStatsSession
			return cli.Handler{
				RerunArgv: func() []string { return append([]string(nil), rerunArgs...) },
				// 收尾放在框架终态钩子上，覆盖成功、usage 错误、求值超时、取消与输出失败（含 start 帧
				// 与最终 envelope 写不出去）；写且只写一行。
				Terminal: func(args []string) func(cli.DiagnosticOutcome) {
					// 只有带过滤表达式的调用才进入统计分母：没有过滤式的 search 不是「一次过滤使用」。
					if len(args) != 1 {
						return nil
					}
					stats = startRegexStats(deps.RegexStats, searchDescriptor)
					if stats == nil {
						return nil
					}
					return stats.finish
				},
				Stream: func(ctx context.Context, args []string, out cli.ItemSink) (cli.StreamEnd, error) {
					request, err := validateSearch(cmd, args, selectRaw, limitRaw, stats.observer())
					if err != nil {
						return cli.StreamEnd{}, err
					}
					rerunArgs = rerunArguments(args, cmd, selectRaw, limitRaw)
					if deps.Resolve == nil {
						return cli.StreamEnd{}, protocol.NewError(protocol.CategoryInternal,
							protocol.CodeInternal, "Traffic search is not assembled", nil)
					}
					reader, err := deps.Resolve(ctx)
					if err != nil {
						return cli.StreamEnd{}, err
					}
					if reader == nil {
						return cli.StreamEnd{}, protocol.NewError(protocol.CategoryInternal,
							protocol.CodeInternal, "Traffic search has no traffic source", nil)
					}
					outcome, err := runSearch(ctx, reader, request, deps.Limits.withDefaults())
					if err != nil {
						// 到这里还没有输出任何 item：失败必须整体失败，不能把半段结果说成完整查询。
						return cli.StreamEnd{}, err
					}
					for _, item := range outcome.items {
						if err := out.Emit(item, renderTrafficItemText(item)); err != nil {
							return cli.StreamEnd{}, err
						}
					}
					summary := searchSummaryItem{ItemType: "summary", Summary: outcome.summary}
					if err := out.Emit(summary, renderSummaryText(outcome.summary)); err != nil {
						return cli.StreamEnd{}, err
					}
					return cli.StreamEnd{Warnings: outcome.warnings}, nil
				},
			}
		},
	}
}

// fieldList 把投影字段表渲染成 help 文本里的逗号列表。
//
// help 与校验共用同一份字段表，避免文档里列出的允许值随实现漂移。
func fieldList(fields []projection.Field) string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		names = append(names, string(field))
	}
	return strings.Join(names, ", ")
}

// selectHelp 返回 `--select` 帮助里的字段列表。
//
// 列表来自投影包的闭合集合，帮助不会与校验分叉。
func selectHelp() string {
	return fieldList(projection.SupportedFields())
}

// validateSearch 完成全部 usage 校验，返回可直接执行的输入。
//
// 顺序固定为 `--round` → `--limit` → `--select` → 过滤表达式。所有校验都是纯计算，因此非法输入
// 不会探测 Whistle、不会创建 get-data 客户端；`--round` 必须最先判，它是“命令不支持的能力”，
// 不能被同一行的其他非法参数掩盖。
//
// observer 透传给 filter.Compile：usage 阶段（包含正则语法错误与不支持的构造）也要能被统计到，
// 这正是「不支持占比」的分母来源。observer 为 nil 表示当前构建不统计。
func validateSearch(
	cmd *cobra.Command,
	args []string,
	selectRaw []string,
	limitRaw string,
	observer filter.RegexObserver,
) (searchRequest, error) {
	if cmd.Flags().Changed("round") {
		return searchRequest{}, roundUnsupportedError()
	}
	limit, err := parseSearchLimit(limitRaw)
	if err != nil {
		return searchRequest{}, err
	}
	// 没传 --select 时传 nil 让投影包使用 search 的默认预设；传了（包括空值）就完全替代默认。
	var supplied []string
	if cmd.Flags().Changed("select") {
		supplied = selectRaw
	}
	selection, err := projection.Resolve(supplied, projection.Default(projection.UseCaseSearch))
	if err != nil {
		return searchRequest{}, err
	}
	var compiled *filter.Filter
	if len(args) == 1 {
		compiled, err = filter.Compile(args[0], filter.Options{Observer: observer})
		if err != nil {
			return searchRequest{}, err
		}
	}
	return searchRequest{compiled: compiled, selection: selection, limit: limit}, nil
}

// parseSearchLimit 校验 `--limit`：只接受 canonical 十进制 1–500。
//
// 空值、前导零、符号、小数、指数与超限都报 usage 错误，不 clamp、不 trim：让 `--limit=007` 静默
// 等于 `--limit=7` 会让 Agent 以为限制是它写下的那个数。
func parseSearchLimit(raw string) (int, error) {
	const message = "Traffic search limit must be a canonical integer from 1 to 500"
	if raw == "" {
		return 0, limitUsageError(protocol.CodeArgumentInvalid, message, raw)
	}
	value, failure := provision.ParseDecimal(raw, 1, SearchMaximumLimit, protocol.CodeArgumentInvalid, message)
	if failure != nil {
		failure.Details["option"] = "--limit"
		return 0, failure
	}
	if value == nil {
		// ParseDecimal 只对空串返回 (nil, nil)；上面的分支已经拦掉空串，这里防御性兜底。
		return 0, limitUsageError(protocol.CodeArgumentInvalid, message, raw)
	}
	return *value, nil
}

// limitUsageError 构造 `--limit` 的 usage 错误。
func limitUsageError(code, message, raw string) *protocol.Error {
	failure := provision.DecimalUsageError(code, message, raw, 1, SearchMaximumLimit)
	failure.Details["option"] = "--limit"
	return failure
}

// rerunArguments 构造聚合超限 hint 在命令路径之后附带的参数。
//
// 只回放本次显式给出的输入：过滤表达式（位置参数）与显式 `--select`/`--limit`。省略默认值，这样
// 重跑建议与本次调用的语义一致，又不会因为把默认值写成显式 flag 而在将来改变行为。
// 过滤器以 `-` 开头时命令行本身需要 `--` 才能传入，这里不做特殊处理：拼出 `--` 会让框架追加的
// `--format ndjson` 变成位置参数，hint 反而更不可执行。
func rerunArguments(args []string, cmd *cobra.Command, selectRaw []string, limitRaw string) []string {
	var out []string
	if len(args) == 1 {
		out = append(out, args[0])
	}
	if cmd.Flags().Changed("select") {
		for _, field := range selectRaw {
			out = append(out, "--select", field)
		}
	}
	if cmd.Flags().Changed("limit") {
		out = append(out, "--limit", limitRaw)
	}
	return out
}

// searchTrafficItem 是 search 的 traffic stream item。
//
// 字段与投影包的计量形状 (`projection.MeasureItem`) 完全一致：单 item 预算检查与真正写出的字节
// 必须是同一份形状，否则 wrapper 的字节会被漏算。
type searchTrafficItem struct {
	ItemType string          `json:"itemType"`
	Traffic  projection.Item `json:"traffic"`
}

// searchSummaryItem 是 search 的终态 summary item。
//
// 成功 stream 必须恰好有一条 summary 且位于全部 traffic items 之后；它是“本次读了什么、命中了
// 什么、为什么不是全部”的唯一事实来源。
type searchSummaryItem struct {
	ItemType string        `json:"itemType"`
	Summary  searchSummary `json:"summary"`
}

// searchSummary 是 search 的公开 summary。
//
// 计数含义见 docs/traffic-commands.md：scannedCount 是 w2x 实际求值的条数（下推时不
// 等于缓存条数），matchedCount 是过滤结果为 true 的条数，returnedCount 是入选 top-N 的条数，
// truncated 表示匹配多于返回。source 是本次读取区间与覆盖面，completeness 是保留项与覆盖面的
// 聚合结论。
type searchSummary struct {
	ScannedCount      int                  `json:"scannedCount"`
	MatchedCount      int                  `json:"matchedCount"`
	ReturnedCount     int                  `json:"returnedCount"`
	Truncated         bool                 `json:"truncated"`
	Pushdown          searchPushdown       `json:"pushdown"`
	ReadBytes         int64                `json:"readBytes"`
	Source            source.Source        `json:"source"`
	Completeness      capture.Completeness `json:"completeness"`
	FilterDiagnostics filter.Diagnostics   `json:"filterDiagnostics"`
}

// searchPushdown 是 summary 里的下推事实。
//
// applied 为 true 时 field/url 给出真正交给 Whistle 的必要条件；为 false 时 reason 是 filter 包的
// 闭合原因码。没有过滤表达式时三者都是 null：没有需要下推的条件，也不能伪造一个原因码。
type searchPushdown struct {
	Applied bool    `json:"applied"`
	Field   *string `json:"field"`
	URL     *string `json:"url"`
	Reason  *string `json:"reason"`
}

// describePushdown 把 filter 包的下推结果投影成公开形状。
func describePushdown(pushdown filter.Pushdown) searchPushdown {
	if !pushdown.Applied {
		out := searchPushdown{}
		if pushdown.Reason != "" {
			reason := pushdown.Reason
			out.Reason = &reason
		}
		return out
	}
	field := string(pushdown.Field)
	url := pushdown.URL
	return searchPushdown{Applied: true, Field: &field, URL: &url}
}

// searchOutcome 是一次 search 的完整输出。
type searchOutcome struct {
	// items 已按 startedAt DESC、trafficId DESC 排序，并已套用单 item / 合计预算降级。
	items []searchTrafficItem
	// summary 是终态事实。
	summary searchSummary
	// warnings 是聚合后的公开 warning，由框架写在 envelope / end 帧上，不重复进 summary。
	warnings []protocol.Warning
}

// runSearch 执行一次 search：全量扫描、过滤求值、投影后的有界 top-N 与 summary 组装。
//
// 它在返回前完成全部可能失败的工作（扫描、求值、投影、字节计量），所以调用方可以在拿到结果后
// 直接逐条 Emit：开始输出后不再有致命失败，NDJSON 不会出现“已交付部分 item 才发现错误”的
// 半成品。过滤求值使用一份累计求值预算（R26）：只有过滤器真正求值的时间被计入，
// get-data 的读取、JSON 解码、规范化与投影都不计，所以慢读取不会把合法查询变成
// FILTER_EVALUATION_TIMEOUT（traffic-filter.md §4）。search 没有整体墙钟上限，I/O 由 get-data
// 适配器自己的超时档位约束。
func runSearch(ctx context.Context, reader Reader, request searchRequest, limits Limits) (searchOutcome, error) {
	// 预算只建一次并按谓词累计：每条记录重建会退化成“单条记录预算”，整次扫描的 5s 限制失效。
	budget := filter.NewEvaluationBudget(limits.FilterBudget)

	top := newTopN(request.limit)
	diagnostics := newDiagnosticsTally()
	scanned := 0
	matched := 0
	pushdown := request.pushdown()
	visit := func(record capture.Capture) error {
		scanned++
		if request.compiled == nil {
			matched++
			top.offer(newSearchCandidate(record, request.selection))
			return nil
		}
		evaluation, err := request.compiled.EvaluateWithBudget(ctx, source.Fields(record), budget)
		if err != nil {
			return err
		}
		switch evaluation.Value {
		case filter.TruthTrue:
			matched++
			top.offer(newSearchCandidate(record, request.selection))
		case filter.TruthUnknown:
			// unknown 不算匹配，但必须留诊断：否则 Agent 无法知道“没匹配”是因为条件为假还是
			// 因为字段读不到。
			diagnostics.add(evaluation)
		}
		return nil
	}
	scan, err := reader.Scan(ctx, source.ScanOptions{Pushdown: pushdown, Visit: visit})
	if err != nil {
		return searchOutcome{}, err
	}

	items, degraded, err := projectMatches(top.items, scan.Source, limits)
	if err != nil {
		return searchOutcome{}, err
	}
	outcome := searchOutcome{
		items: items,
		summary: searchSummary{
			ScannedCount:      scanned,
			MatchedCount:      matched,
			ReturnedCount:     len(items),
			Truncated:         matched > len(items),
			Pushdown:          describePushdown(pushdown),
			ReadBytes:         scan.ReadBytes,
			Source:            scan.Source,
			Completeness:      summarizeCompleteness(items, scan.Source.Coverage),
			FilterDiagnostics: diagnostics.freeze(),
		},
		// 聚合口径是入选 top-N 的 matched distinct trafficId：扫描在内存里只为入选项保留投影后
		// 的 item 与标量事实，不会为了 warning 计数再保留一份全部匹配项（R25 的有界要求）。
		warnings: warnings.Aggregate(top.warningCaptures(), degraded, warnings.ScopeMatchedDistinctTrafficID),
	}
	return outcome, nil
}

// projectMatches 补齐 source 并套用单 item 与合计字节预算。
//
// 投影已经在扫描阶段完成：这里只补扫描结束后才知道的 source，再按预算决定是否降级。
//
// 合计预算的判断与单 item 判断复用同一条降级规则（`projection.BoundItem`）：预算已用尽时把本次
// 上限传成 0，必然触发“只含身份的最小 item + projection-limit”，不需要另写一份降级结构。降级
// 的 trafficId 必须返回给调用方，否则 warnings 只能看到单 item 超限、看不到合计超限。
func projectMatches(
	records []searchCandidate,
	origin source.Source,
	limits Limits,
) ([]searchTrafficItem, []string, error) {
	items := make([]searchTrafficItem, 0, len(records))
	degraded := make([]string, 0)
	retained := 0
	for _, record := range records {
		item := record.item
		item.Source = origin
		size, err := projection.MeasureItem(item)
		if err != nil {
			return nil, nil, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
				"Traffic projection could not be measured", nil)
		}
		itemBytes := limits.MaxItemBytes
		if retained+size > limits.ProjectionBudgetBytes {
			itemBytes = 0
		}
		bounded, limited, err := projection.BoundItem(item, itemBytes)
		if err != nil {
			return nil, nil, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
				"Traffic projection could not be bounded", nil)
		}
		if limited {
			degraded = append(degraded, record.trafficID)
		} else {
			retained += size
		}
		items = append(items, searchTrafficItem{ItemType: "traffic", Traffic: bounded})
	}
	return items, degraded, nil
}

// summarizeCompleteness 聚合计入输出项与本次覆盖面的完整性。
//
// 逐项 complete 只有全部保留项都完整才算完整；coverage 存在已知缺口
// （cursor-missing-during-scan / scan-page-budget）时同样不完整，但没有具体字段损失，因此只把
// complete 置 false、不追加 reason —— 原因在 summary.source.coverage 里，闭集合里也没有能表达
// “扫描跨度不连续”的 capture reason（ADR 0018 R27 删掉了 cursor-gap）。
func summarizeCompleteness(items []searchTrafficItem, coverage source.Coverage) capture.Completeness {
	complete := coverage.Continuity == source.ContinuityUnknown
	reasons := make([]capture.Reason, 0, len(items))
	for _, item := range items {
		if !item.Traffic.Completeness.Complete {
			complete = false
		}
		reasons = append(reasons, item.Traffic.Completeness.Reasons...)
	}
	return capture.FreezeCompleteness(complete, reasons)
}

// searchCandidate 是 top-N 保留的一条匹配。
//
// 扫描阶段就按已解析的 --select 投影成公开 item，只保留本次输出真正需要的字段：未选中的正文、
// headers 与 rules 不会随 capture 留在进程里。facts 只含 warning 聚合需要的标量事实（不含
// 正文/headers），所以保留内存与 --select 相称，而排序、去重与计数仍用同一组键。
type searchCandidate struct {
	startedAt string
	trafficID string
	item      projection.Item
	facts     capture.Capture
}

// newSearchCandidate 把一条求值完成的 capture 裁剪成可保留的候选。
//
// 裁剪不改变排序与计数语义：startedAt/trafficId 原样保留，matchedCount 仍由调用方按全量求值
// 累计；投影只是提前做了，输出形状与扫描结束后再投影完全一致。
func newSearchCandidate(record capture.Capture, selection []projection.Field) searchCandidate {
	return searchCandidate{
		startedAt: record.StartedAt,
		trafficID: record.TrafficID,
		item: projection.Item{
			TrafficID:      record.TrafficID,
			State:          record.State,
			Completeness:   record.Completeness,
			MetadataIssues: record.MetadataIssues,
			Selected:       projection.Project(record, selection),
		},
		// facts 是显式白名单，不是整条 capture：投影不会改变 warning 聚合的结论，但保留整条
		// capture 会把未选中的正文一起留住。
		facts: warningFacts(record),
	}
}

// warningFacts 裁出 warning 聚合需要的标量事实（不含正文、headers 与 rules）。
//
// search 与 wait 都用它保留已交付项的聚合输入：`warnings.Aggregate` 只读这些字段，保留整条 capture
// 会让进程按已交付条数再存一份正文，违背“交付即释放正文”（R02）。
func warningFacts(record capture.Capture) capture.Capture {
	return capture.Capture{
		TrafficID:      record.TrafficID,
		State:          record.State,
		Status:         record.Status,
		Tunnel:         record.Tunnel,
		Completeness:   record.Completeness,
		MetadataIssues: record.MetadataIssues,
	}
}

// topN 维护按 startedAt DESC、trafficId DESC 排序的前 limit 条匹配项。
//
// 扫描从最旧向新进行，所以“比当前最后一名更旧”的匹配只在计数上体现，不进入集合。达到 limit 后
// 仍要读完缓存：matchedCount/truncated 必须来自全量求值，不能靠提前停止伪造“全都在这”。
type topN struct {
	limit int
	items []searchCandidate
}

// newTopN 构造 top-N 收集器。
func newTopN(limit int) *topN { return &topN{limit: limit} }

// offer 在必要时把候选插入并保持有界。
func (t *topN) offer(candidate searchCandidate) {
	index := sort.Search(len(t.items), func(i int) bool {
		return compareCandidateOrder(t.items[i], candidate) >= 0
	})
	if index < len(t.items) && compareCandidateOrder(t.items[index], candidate) == 0 {
		// 同一 trafficId 且同一 startedAt 的重复记录只保留一份：Whistle 分页边界重叠时可能重复
		// 回调同一条记录，重复输出会让 returnedCount 与 Agent 看到的条数对不上。
		return
	}
	if index >= t.limit {
		return
	}
	t.items = append(t.items, searchCandidate{})
	copy(t.items[index+1:], t.items[index:])
	t.items[index] = candidate
	if len(t.items) > t.limit {
		t.items = t.items[:t.limit]
	}
}

// warningCaptures 返回聚合 warning 需要的标量事实。
func (t *topN) warningCaptures() []capture.Capture {
	out := make([]capture.Capture, 0, len(t.items))
	for _, item := range t.items {
		out = append(out, item.facts)
	}
	return out
}

// compareCandidateOrder 比较两条匹配的输出顺序：startedAt DESC，相同时 trafficId DESC。
//
// startedAt 是规范化层固定格式 `2006-01-02T15:04:05.000Z`（UTC 毫秒），字典序即时间序，因此不需要
// 逐条解析时间戳。trafficId 用字节序比较作为稳定 tie-break。
func compareCandidateOrder(a, b searchCandidate) int {
	if a.startedAt != b.startedAt {
		if a.startedAt > b.startedAt {
			return -1
		}
		return 1
	}
	return strings.Compare(b.trafficID, a.trafficID)
}

// diagnosticsTally 增量聚合 filter 的 unknown 诊断。
//
// search 对每条 capture 只求值一次，因此不需要按 trafficId 去重的 ID 集合：状态只有“计数 + 8 个
// 字段计数器”，大小与匹配数量无关。代价是同一 trafficId 若在缓存里重复出现会被计两次；这是有界
// 计数的已知限制（见 docs/traffic-commands.md）。
type diagnosticsTally struct {
	unknown int
	byField map[filter.Field]int
}

// newDiagnosticsTally 构造计数器。
func newDiagnosticsTally() *diagnosticsTally {
	return &diagnosticsTally{byField: make(map[filter.Field]int, len(filter.AllFields))}
}

// add 记录一次 unknown 求值。
func (d *diagnosticsTally) add(evaluation filter.Evaluation) {
	d.unknown++
	for _, field := range evaluation.UnknownFields {
		d.byField[field]++
	}
}

// freeze 返回公开形状。
//
// UnknownByField 永远非 nil：JSON 输出必须是 `{}` 而不是 `null`，否则调用方要处理两种空值。
func (d *diagnosticsTally) freeze() filter.Diagnostics {
	byField := make(map[filter.Field]int, len(d.byField))
	for _, field := range filter.AllFields {
		if count := d.byField[field]; count > 0 {
			byField[field] = count
		}
	}
	return filter.Diagnostics{UnknownCount: d.unknown, UnknownByField: byField}
}

// renderTrafficItemText 渲染一条 traffic item 的 text 块。
//
// 头部（Traffic/State/Source）与结尾的 Completeness 行由命令层拼装，投影块与 metadata 归因行来自
// `internal/traffic/text`：text 只是另一种呈现方式，字段内容与 JSON 输出完全一致。
func renderTrafficItemText(item searchTrafficItem) string {
	traffic := item.Traffic
	lines := []string{
		"Traffic: " + traffic.TrafficID,
		"State: " + string(traffic.State),
		sourceLine(traffic.Source),
	}
	lines = append(lines, text.Selected(traffic.Selected)...)
	lines = append(lines, text.MetadataIssues(traffic.MetadataIssues)...)
	lines = append(lines, completenessLine(traffic.Completeness))
	return strings.Join(lines, "\n") + "\n"
}

// renderSummaryText 渲染 summary 的 text 块。
//
// 行集合固定：计数、下推事实、读取字节、source/coverage、completeness 与过滤诊断。text 输出没有
// 结构化的 summary item，所以这些事实必须都在这里出现。
func renderSummaryText(summary searchSummary) string {
	lines := []string{
		fmt.Sprintf("Summary: %d/%d matching items returned", summary.ReturnedCount, summary.MatchedCount),
		fmt.Sprintf("Scanned: %d", summary.ScannedCount),
		fmt.Sprintf("Truncated: %t", summary.Truncated),
		pushdownLine(summary.Pushdown),
		fmt.Sprintf("Read bytes: %d", summary.ReadBytes),
		sourceLine(summary.Source),
		coverageLine(summary.Source.Coverage),
		completenessLine(summary.Completeness),
		diagnosticsLine(summary.FilterDiagnostics),
	}
	return strings.Join(lines, "\n") + "\n"
}

// sourceLine 渲染 source 引用。
func sourceLine(origin any) string {
	value, ok := origin.(source.Source)
	if !ok {
		// 投影把 source 当不透明字段透传；装配异常时输出 null 而不是猜一个形状。
		return "Source: null"
	}
	return fmt.Sprintf("Source: %s %s %s", value.Kind, value.SessionID, value.SourceEpoch)
}

// coverageLine 渲染本次读取的覆盖面。
func coverageLine(coverage source.Coverage) string {
	return fmt.Sprintf("Coverage: %s continuity=%s reasons=%s",
		coverage.Scope, coverage.Continuity, strings.Join(coverage.ReasonCodes, ","))
}

// completenessLine 渲染完整性事实，reason 只在存在时附在括号里。
func completenessLine(completeness capture.Completeness) string {
	state := "incomplete"
	if completeness.Complete {
		state = "complete"
	}
	if len(completeness.Reasons) == 0 {
		return "Completeness: " + state
	}
	reasons := make([]string, 0, len(completeness.Reasons))
	for _, reason := range completeness.Reasons {
		reasons = append(reasons, string(reason))
	}
	return fmt.Sprintf("Completeness: %s (%s)", state, strings.Join(reasons, ", "))
}

// pushdownLine 渲染下推事实。
func pushdownLine(pushdown searchPushdown) string {
	if pushdown.Applied {
		field := "url"
		if pushdown.Field != nil {
			field = *pushdown.Field
		}
		url := ""
		if pushdown.URL != nil {
			url = *pushdown.URL
		}
		return fmt.Sprintf("Pushdown: applied field=%s url=%q", field, url)
	}
	if pushdown.Reason != nil {
		return "Pushdown: not applied (" + *pushdown.Reason + ")"
	}
	return "Pushdown: not applied"
}

// diagnosticsLine 渲染过滤诊断。
func diagnosticsLine(diagnostics filter.Diagnostics) string {
	if diagnostics.UnknownCount == 0 {
		return "Filter diagnostics: unknown=0"
	}
	parts := make([]string, 0, len(diagnostics.UnknownByField))
	for _, field := range filter.AllFields {
		if count := diagnostics.UnknownByField[field]; count > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", field, count))
		}
	}
	return fmt.Sprintf("Filter diagnostics: unknown=%d (%s)",
		diagnostics.UnknownCount, strings.Join(parts, ", "))
}
