package traffic

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/observers"
	"w2x/internal/session/provision"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
	traffictext "w2x/internal/traffic/text"
	"w2x/internal/traffic/wait"
	"w2x/internal/traffic/warnings"
)

// `--count` 与 `--timeout` 的边界（COMMANDS §1.3）。
//
// count 上限直接引用观察状态机的 MaxCount：命令层与状态机对“最多收几条”只能有一个数字，否则
// 命令接受、状态机拒绝的差值会变成运行期的 internal 错误。
const (
	// WaitDefaultCount 是 `--count` 的默认值：默认只等一条最能代表动作的结果。
	WaitDefaultCount = 1
	// WaitMaximumCount 是 `--count` 的上限。
	WaitMaximumCount = observe.MaxCount
	// WaitDefaultTimeout 是 `--timeout` 的默认值。
	WaitDefaultTimeout = 30 * time.Second
	// WaitMinimumTimeout 是 `--timeout` 的下限（含）。
	WaitMinimumTimeout = time.Second
	// WaitMaximumTimeout 是 `--timeout` 的上限（含）。更长的观察应由调用方显式重启，而不是让一个
	// 进程占着会话一整天。
	WaitMaximumTimeout = 24 * time.Hour
)

// waitTimeoutPattern 是 `--timeout` 的 canonical 语法：正整数 + s/m/h 单位。
//
// 与 `--limit`/`--count` 的十进制校验同口径，不接受前导零、小数、空白、符号或复合时长（`1h30m`）：
// 同一时长只有一种写法，Agent 看到的限制就是实际生效的限制。
var waitTimeoutPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)(s|m|h)$`)

// Observer 是观察者状态文件写入端（生产实现是 `*observers.Writer`）。
//
// 命令层只依赖这三个动作：定期上报计数、阶段变化立即落盘、结束时删除文件。这样单测可以用假实现
// 断言调用顺序，而“文件真的原子写、真的被删除”由 observers 包与命令层的真实写入端用例分别证明。
type Observer interface {
	// Update 用最新计数替换内存里的计数；返回的失败是上一次写入的 sticky 失败。
	Update(observers.Counters) error
	// SetPhase 切换阶段并立即写一次。
	SetPhase(observers.Phase) error
	// Close 停止定期写入并删除状态文件；必须幂等。
	Close() error
}

// ObserverRegistrar 注册一个观察者状态文件写入端。
//
// 参数是 ready 里的三个身份事实：sessionId、sourceEpoch（运行 incarnation）与 observationId。
// 它们必须来自刚准备好的观察，不能由命令层重新生成，否则状态文件会描述另一个观察。
type ObserverRegistrar func(ctx context.Context, sessionID, incarnation, observationID string) (Observer, error)

// Observation 是一次已准备好的观察（生产实现是 `*wait.Observation`）。
//
// 命令层只读 ready、计数快照与 source，并把 `Run` 的事件转成输出；观察状态机、Session 故障检测和
// 读取语义都在源层，这里不重写一份。准备成功后必须 Close，即使 Run 没有执行。
type Observation interface {
	// Close 释放本观察专用的读取资源；必须幂等，只能在 Run 结束后或未调用 Run 时执行。
	Close()
	// Ready 返回 ready 帧字段。
	Ready() wait.Ready
	// ObservationID 返回本次观察的标识。
	ObservationID() string
	// SessionID 返回目标 Session UUID。
	SessionID() string
	// Counters 返回累计计数快照（可并发读取）。
	Counters() wait.Counters
	// Snapshot 返回最近一轮 Apply 之后的状态机快照（可并发读取）。
	Snapshot() observe.Snapshot
	// Source 返回最近一次读取的 source DTO；ok 为 false 表示还没有读取过。
	Source() (source.Source, bool)
	// Run 驱动观察直到结束，把每个事件交给 emit。
	Run(ctx context.Context, emit func(observe.Event) error) error
}

// WaitEntry 是源层观察入口（生产实现是 `*wait.Entry`）。
type WaitEntry interface {
	// Prepare 完成准入、固定起点与身份，并建立观察状态机。
	Prepare(ctx context.Context, options wait.Options) (Observation, error)
}

// adaptWaitEntry 把源层的具体观察入口收窄成命令层接口。
//
// `*wait.Entry.Prepare` 的返回类型是具体类型，无法直接满足返回 Observation 接口的方法集；这一层
// 适配同时把 nil 观察转成稳定的 internal 错误，避免准备成功却拿到不可用的观察。
type waitEntryAdapter struct {
	entry *wait.Entry
}

// Prepare 见 WaitEntry。
func (a waitEntryAdapter) Prepare(ctx context.Context, options wait.Options) (Observation, error) {
	observation, err := a.entry.Prepare(ctx, options)
	if err != nil {
		return nil, err
	}
	if observation == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic observation is not available", nil)
	}
	return observation, nil
}

// waitRequest 是通过全部 usage 校验之后的观察输入。
type waitRequest struct {
	compiled  *filter.Filter
	selection []projection.Field
	count     int
	timeout   time.Duration
}

// waitDescriptor 是 `traffic wait` 的稳定身份。
//
// 命令注册与正则专项统计共用这一份，理由同 searchDescriptor。
var waitDescriptor = protocol.Descriptor{ID: "traffic.wait", DataVersion: 2}

// WaitModule 返回 `traffic wait` 命令。
//
// 它是观察 stream（`Module.Collection == nil` + `Handler.Prepare`）：默认 NDJSON、拒绝显式 JSON，
// start 帧推迟到准入/起点/身份固定之后。准备失败（过滤语法、参数、Session 未运行）按 start 前错误
// 走 stderr 与退出码；start 之后只有唯一的 end 帧。
func WaitModule(deps Deps) cli.Module {
	return cli.Module{
		Path:         []string{"traffic", "wait"},
		Short:        "Wait for new traffic matching a filter",
		Descriptor:   waitDescriptor,
		MaxItemBytes: projection.DefaultItemBytes,
		Bind: func(cmd *cobra.Command) cli.Handler {
			var selectRaw []string
			var countRaw, timeoutRaw, round string
			// 过滤式必填：wait 的目的是“等到匹配这条表达式的请求”，没有表达式的等待无法验收。
			// Cobra 默认只显示 leaf 名；把位置参数写进 Use，`--help` 的 Usage 才不会漏掉必填项。
			cmd.Use = "wait <filter>"
			cmd.Args = roundAwareArgs(cobra.ExactArgs(1))
			cmd.Flags().StringArrayVar(&selectRaw, "select", nil,
				"Traffic field to return (repeatable): "+selectHelp())
			// 默认值由常量派生，避免 help 文本、默认值与区间校验出现三个不同数字。
			cmd.Flags().StringVar(&countRaw, "count", strconv.Itoa(WaitDefaultCount),
				"Distinct matching traffic items required (1..500)")
			cmd.Flags().StringVar(&timeoutRaw, "timeout",
				fmt.Sprintf("%ds", int64(WaitDefaultTimeout/time.Second)),
				"Observation timeout, integer with s/m/h unit (1s..24h)")
			// `--round` 只用于明确拒绝：注册它（而不是“未知选项”）才能让 Agent 看到这不是拼写
			// 错误，而是一个已移除的能力。
			cmd.Flags().StringVar(&round, "round", "",
				"Round ID (unsupported: Round traffic is not available)")
			// `--new` 刻意不注册：wait 只看 ready 之后的新请求，这个参数没有意义（ADR 0019 R35），
			// 传了必须按未知参数报 usage 错误，而不是被静默接受。
			cmd.Long = "Wait until the target session receives new traffic that matches a filter.\n\n" +
				"Non-regex m: patterns match HTTP method tokens (RFC 9110 tchar) exactly, case-insensitively (m:post, m:get,post). " +
				"Non-regex s: patterns match three-digit status codes (100..999) or Nxx ranges (N=1..9; x is case-insensitive), " +
				"e.g. s:500, s:5xx, s:500,502 or s:4xx,500. Comma-separated items are ORed; empty items and " +
				"whitespace are invalid, including in quoted patterns. Invalid forms return FILTER_SYNTAX_INVALID " +
				"(exit 2). Missing method/status is unknown. /regex/ patterns keep their regex semantics.\n\n" +
				"The command admits the session, fixes the observation boundary at the current end of " +
				"Whistle's retained cache and only then writes the ready frame. Every request that appears " +
				"after ready is a candidate; records that were already retained when the command started " +
				"never match (there is no `--new`: waiting for new traffic is the only mode). Trigger the " +
				"action under test only after the ready frame, not after the process starts and not after a " +
				"fixed sleep.\n\n" +
				"The observation ends successfully in two cases: the requested number of distinct final " +
				"results was delivered (`summary.reason=matched`), or `--timeout` expired " +
				"(`summary.reason=timeout`). Both exit 0; a timeout never proves that the request did not " +
				"happen, so re-check retained history with `traffic search` before concluding.\n\n" +
				"Delivered items stream in final-state order and carry `observation` (selectionIndex, " +
				"firstMatchedAt, selectedByFilter, finalFilterResult) next to the traffic projection. " +
				"CONNECT tunnels are skipped unless the filter explicitly asks for `m:CONNECT`/`tunnel://`; " +
				"TRAFFIC_HTTPS_NOT_DECRYPTED points at hosts whose HTTPS decryption failed. If the session is " +
				"stopped, killed or restarted while waiting, the command ends with the specific " +
				"SESSION_NOT_RUNNING/SESSION_CHANGED-style error instead of a successful summary.\n\n" +
				"NDJSON is the default output; explicit JSON is rejected with CLI_FORMAT_UNSUPPORTED because a " +
				"single JSON envelope would hide the ready handshake until the observation ends. `--round` is " +
				"rejected with TRAFFIC_ROUND_UNSUPPORTED: the Go build keeps no Round traffic store." + identityRetryHelp
			cmd.Example = "  w2x traffic wait '/api/login' --select summary --select rules\n" +
				"  w2x traffic wait 'm:post && resB:/token/i' --count 2 --timeout 1m --format text\n" +
				"  W2X_SESSION=<uuid> w2x traffic wait 'd:api.example.test' --timeout 10s"
			// stats 由 Terminal 在写任何输出之前建立：它在准备阶段之前就存在，因此 start 帧写不出去时
			// 统计仍然按真实终态收尾。
			var stats *regexStatsSession
			return cli.Handler{
				// wait 的过滤式必填，所以每次执行都记一行；收尾只有一个出口——框架终态钩子，它覆盖
				// 准备失败（含 usage 错误）、start 帧写失败、观察期失败/取消与正常结束。
				Terminal: func([]string) func(cli.DiagnosticOutcome) {
					stats = startRegexStats(deps.RegexStats, waitDescriptor)
					if stats == nil {
						return nil
					}
					return stats.finish
				},
				Prepare: func(ctx context.Context, args []string) (*cli.PreparedObservation, error) {
					request, err := validateWait(cmd, args, selectRaw, countRaw, timeoutRaw, stats.observer())
					if err != nil {
						return nil, err
					}
					return prepareWait(ctx, deps, request)
				},
			}
		},
	}
}

// validateWait 完成全部 usage 校验，返回可直接执行的输入。
//
// 顺序固定为 `--round` → `--count` → `--timeout` → `--select` → 过滤表达式，与 search 的
// “先拒绝已移除能力，再校验本命令参数”一致。全部校验都是纯计算：非法输入不会构造生产依赖、不会
// 探测 Session，也不会暴露“目标是哪个会话”。
//
// observer 透传给 filter.Compile，用法与理由见 validateSearch。
func validateWait(
	cmd *cobra.Command,
	args []string,
	selectRaw []string,
	countRaw, timeoutRaw string,
	observer filter.RegexObserver,
) (waitRequest, error) {
	if cmd.Flags().Changed("round") {
		return waitRequest{}, roundUnsupportedError()
	}
	count, err := parseWaitCount(countRaw)
	if err != nil {
		return waitRequest{}, err
	}
	timeout, err := parseWaitTimeout(timeoutRaw)
	if err != nil {
		return waitRequest{}, err
	}
	// 没传 --select 时传 nil 让投影包使用 wait 的默认预设（summary）；传了（包括空值）就完全替代。
	var supplied []string
	if cmd.Flags().Changed("select") {
		supplied = selectRaw
	}
	selection, err := projection.Resolve(supplied, projection.Default(projection.UseCaseWait))
	if err != nil {
		return waitRequest{}, err
	}
	compiled, err := filter.Compile(args[0], filter.Options{Observer: observer})
	if err != nil {
		return waitRequest{}, err
	}
	return waitRequest{compiled: compiled, selection: selection, count: count, timeout: timeout}, nil
}

// parseWaitCount 校验 `--count`：只接受 canonical 十进制 1–500。
//
// 空值、前导零、符号、小数、指数与超限都报 usage 错误，不 clamp、不 trim；与 `--limit` 共用同一份
// 十进制解析，两个命令不会对“007”给出不同结论。
func parseWaitCount(raw string) (int, error) {
	const message = "Traffic wait count must be a canonical integer from 1 to 500"
	if raw == "" {
		return 0, waitCountUsageError(raw)
	}
	value, failure := provision.ParseDecimal(raw, 1, WaitMaximumCount,
		protocol.CodeArgumentInvalid, message)
	if failure != nil {
		failure.Details["option"] = "--count"
		return 0, failure
	}
	if value == nil {
		// ParseDecimal 只对空串返回 (nil, nil)；上面的分支已经拦掉空串，这里防御性兜底。
		return 0, waitCountUsageError(raw)
	}
	return *value, nil
}

// waitCountUsageError 构造 `--count` 的空值错误。
func waitCountUsageError(raw string) *protocol.Error {
	failure := provision.DecimalUsageError(protocol.CodeArgumentInvalid,
		"Traffic wait count must be a canonical integer from 1 to 500", raw, 1, WaitMaximumCount)
	failure.Details["option"] = "--count"
	return failure
}

// parseWaitTimeout 校验 `--timeout`：正整数加 s/m/h 单位，闭区间 1s–24h。
//
// 不做 trim、不猜单位、不接受复合时长：`30`、`1.5s`、`0s`、`25h`、`1h30m` 都是 usage 错误，
// 因为“看起来接近”的输入被静默修正后，Agent 会以为自己限制的是写下的那个时长。
func parseWaitTimeout(raw string) (time.Duration, error) {
	invalid := func() *protocol.Error {
		return protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid,
			"Traffic wait timeout must be an integer with an s/m/h unit from 1s to 24h",
			protocol.Object{
				"option":  "--timeout",
				"value":   raw,
				"minimum": "1s",
				"maximum": "24h",
			})
	}
	matches := waitTimeoutPattern.FindStringSubmatch(raw)
	if matches == nil {
		return 0, invalid()
	}
	value, err := strconv.ParseInt(matches[1], 10, 64)
	if err != nil {
		return 0, invalid()
	}
	unit := time.Second
	switch matches[2] {
	case "m":
		unit = time.Minute
	case "h":
		unit = time.Hour
	}
	// 乘之前先比上限：一个上百位的数字会在乘法里溢出成负数，从而绕过下面的区间校验。
	if value > int64(WaitMaximumTimeout/unit) {
		return 0, invalid()
	}
	timeout := time.Duration(value) * unit
	if timeout < WaitMinimumTimeout || timeout > WaitMaximumTimeout {
		return 0, invalid()
	}
	return timeout, nil
}

// prepareWait 准备一次观察：准入/起点/身份 → 注册观察者状态文件 → 返回等待阶段。
//
// 全部失败都发生在 start 帧之前：错误直接返回给框架，按 category 写 stderr 并决定退出码，stdout
// 一帧都不写。已经注册的状态文件必须在这里关掉，否则 stats 会在整个命令失败之后继续报告一个
// 不存在的观察者。
func prepareWait(ctx context.Context, deps Deps, request waitRequest) (prepared *cli.PreparedObservation, err error) {
	if deps.Wait == nil || deps.Observers == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic wait is not assembled", nil)
	}
	entry, err := deps.Wait(ctx)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic wait entry is not available", nil)
	}
	observation, err := entry.Prepare(ctx, wait.Options{
		Filter:  request.compiled,
		Count:   request.count,
		Timeout: request.timeout,
	})
	if err != nil {
		return nil, err
	}
	if observation == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic observation is not available", nil)
	}
	var writer Observer
	// 返回前由准备阶段持有资源；只有连同 Close 一起交给框架后才转移所有权。
	// 注册、阶段写入或 ready 校验失败（含 panic）也不能遗留已经准备好的 HTTP 连接。
	cleanup := func() {
		defer observation.Close()
		if writer != nil {
			// 删除失败沿用原语义：不覆盖主结论，残留由 session kill 的 runtime 批次清理。
			_ = writer.Close()
		}
	}
	defer func() {
		if prepared == nil {
			cleanup()
		}
	}()
	ready := observation.Ready()
	if err := validateWaitReady(ready, observation); err != nil {
		return nil, err
	}
	writer, err = deps.Observers(ctx, ready.SessionID, ready.SourceEpoch, ready.ObservationID)
	if err != nil {
		return nil, err
	}
	if writer == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic observer state writer is not available", nil)
	}
	// 准备已完成（边界与身份都已固定），阶段推进到 observing。写入失败按 start 前错误处理：此时还没
	// 有任何输出，不能先发 ready 再报一个准备期问题。
	if err := writer.SetPhase(observers.PhaseObserving); err != nil {
		return nil, observerWriteError(err)
	}
	return &cli.PreparedObservation{
		Run: func(ctx context.Context, out cli.ObservationSink) (cli.StreamEnd, error) {
			return runWait(ctx, out, observation, writer, request.selection, deps.ObserverInterval)
		},
		Close: cleanup,
	}, nil
}

// validateWaitReady 校验 ready 与观察的身份一致。
//
// 状态文件按 ready 的 sessionId/sourceEpoch/observationId 落盘，所以这三个值必须与观察本身一致；
// 不一致说明源层装配有 bug，此时写文件会把观察归到另一个观察或另一代实例上。
func validateWaitReady(ready wait.Ready, observation Observation) error {
	if ready.Mode != wait.ModeTraffic {
		return invalidReadyError("mode")
	}
	if ready.ObservationID == "" || ready.ObservationID != observation.ObservationID() {
		return invalidReadyError("observationId")
	}
	if ready.SessionID == "" || ready.SessionID != observation.SessionID() {
		return invalidReadyError("sessionId")
	}
	if ready.SourceEpoch == "" {
		return invalidReadyError("sourceEpoch")
	}
	if ready.BoundaryKind != observe.BoundaryEndID && ready.BoundaryKind != observe.BoundaryEmpty {
		return invalidReadyError("boundaryKind")
	}
	return nil
}

// invalidReadyError 构造 ready 字段不可信的 internal 错误。
func invalidReadyError(field string) *protocol.Error {
	return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"Traffic observation ready facts are inconsistent", protocol.Object{"field": field})
}

// runWait 写出 ready 并驱动观察，直到 summary 或 failure。
//
// 输出契约见 docs/traffic-commands.md §6：traffic item 逐条流式输出（带 observation），
// summary 之后是成功 end；观察失败只输出唯一 failed end，meta 带快照计数与 source。无论成功、timeout、
// 失败还是取消，框架都通过 PreparedObservation.Close 删除状态文件并释放读取资源。
func runWait(
	ctx context.Context,
	out cli.ObservationSink,
	observation Observation,
	writer Observer,
	selection []projection.Field,
	reportInterval time.Duration,
) (cli.StreamEnd, error) {
	ready := observation.Ready()
	readyItem := waitReadyItem{ItemType: "ready", Ready: ready}
	if err := out.Ready(readyItem, renderWaitReadyText(ready)); err != nil {
		return cli.StreamEnd{}, err
	}
	collector := &waitCollector{
		out:         out,
		writer:      writer,
		selection:   selection,
		observation: observation,
	}
	collector.reporter = startWaitReporter(writer, reportInterval, func() observers.Counters {
		return observerCounters(observation.Counters(), observation.Snapshot())
	})

	var writeErr error
	runErr := func() error {
		// Run 或事件回调 panic 时也先停止上报，避免框架关闭文件后仍有 goroutine 更新它。
		defer func() { writeErr = collector.reporter.close() }()
		return observation.Run(ctx, collector.emit)
	}()
	warnings := collector.aggregateWarnings()

	if runErr != nil {
		// 回调失败（输出已关闭等）：框架按 failed end 收尾，观察者写入失败不能盖过它。
		return cli.StreamEnd{Warnings: warnings}, runErr
	}
	if collector.failure != nil {
		return cli.StreamEnd{Warnings: warnings, Meta: waitFailureMeta(observation)}, collector.failure
	}
	if collector.summary == nil {
		return cli.StreamEnd{Warnings: warnings}, protocol.NewError(protocol.CategoryInternal,
			protocol.CodeInternal, "Traffic observation ended without a terminal event", nil)
	}
	if writeErr != nil {
		// 观察本来要成功结束，但运行期状态文件已经写不进去（Session 已停止/换代或磁盘失败）：这次
		// 观察的结果不能再被当成可用的成功结论，也不能被伪装成普通 timeout。
		return cli.StreamEnd{Warnings: warnings, Meta: waitFailureMeta(observation)},
			observerWriteError(writeErr)
	}
	// waitReason 与 summary.reason 同源，只通过受限枚举上报给框架，供诊断日志区分 matched 与 timeout。
	return cli.StreamEnd{Warnings: warnings, WaitReason: diagnosticWaitReason(collector.summary.Reason)}, nil
}

// diagnosticWaitReason 把状态机 summary.reason 映射到诊断封闭枚举。
func diagnosticWaitReason(reason observe.SummaryReason) cli.WaitReason {
	switch reason {
	case observe.SummaryMatched:
		return cli.WaitReasonMatched
	case observe.SummaryTimeout:
		return cli.WaitReasonTimeout
	default:
		return ""
	}
}

// waitCollector 把观察事件转成输出，并收集 warning 聚合需要的标量事实。
//
// 它只在观察循环的 goroutine 里被调用，自身不需要加锁；写入端的并发上报由 waitReporter 负责。
type waitCollector struct {
	out         cli.ObservationSink
	writer      Observer
	selection   []projection.Field
	observation Observation
	reporter    *waitReporter

	// facts 是已交付 item 的 warning 聚合事实：只保留标量，不保留正文/headers（R02）。
	facts []capture.Capture
	// observationWarnings 是观察级 warning（R28）。它们可能同 code 多条，因此按到达顺序原样保留。
	observationWarnings []protocol.Warning
	summary             *observe.Summary
	failure             *protocol.Error
	delivering          bool
}

// emit 处理一个观察事件。
func (c *waitCollector) emit(event observe.Event) error {
	switch event.Kind {
	case observe.EventItem:
		if event.Item == nil {
			return missingEventError("item")
		}
		item, facts := newWaitTrafficItem(*event.Item, c.selection, c.currentSource())
		if !c.delivering {
			// 第一条终态 item 就是“已收齐并开始输出”的时刻：阶段变化立即落盘，stats 才能看出
			// 观察已经从轮询转入交付。写失败不打断交付，只记录下来交给结束路径决定。
			c.delivering = true
			c.reporter.record(c.writer.SetPhase(observers.PhaseDelivering))
		}
		if err := c.out.Emit(item, renderWaitTrafficText(item)); err != nil {
			return err
		}
		// 输出之后才把事实记进集合：交付失败时这条 item 不等于已经交付。
		c.facts = append(c.facts, facts)
		return nil
	case observe.EventWarning:
		if event.Warning == nil {
			return missingEventError("warning")
		}
		c.observationWarnings = append(c.observationWarnings, *event.Warning)
		return nil
	case observe.EventSummary:
		if event.Summary == nil {
			return missingEventError("summary")
		}
		c.summary = event.Summary
		item := waitSummaryItem{ItemType: "summary", Summary: *event.Summary}
		return c.out.Emit(item, renderWaitSummaryText(*event.Summary))
	case observe.EventFailure:
		if event.Failure == nil {
			return missingEventError("failure")
		}
		c.failure = event.Failure
		return nil
	default:
		return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic observation produced an unknown event", protocol.Object{"kind": string(event.Kind)})
	}
}

// currentSource 返回交付时刻的 source DTO（读取区间随轮询推进）。
func (c *waitCollector) currentSource() any {
	if origin, ok := c.observation.Source(); ok {
		return origin
	}
	return nil
}

// aggregateWarnings 合并观察级 warning 与已交付 item 的截断 warning。
//
// 顺序固定：先按到达顺序保留 R28 的观察级诊断（同 code 多条都要保留），再用
// `warnings.Aggregate` 汇总交付项的 headers/body/rules/metadata/projection 截断事实（按 trafficId
// 去重计数）。
func (c *waitCollector) aggregateWarnings() []protocol.Warning {
	out := append([]protocol.Warning(nil), c.observationWarnings...)
	out = append(out, warnings.Aggregate(c.facts, nil, warnings.ScopeMatchedDistinctTrafficID)...)
	return out
}

// missingEventError 构造“事件缺少对应字段”的 internal 错误。
func missingEventError(kind string) *protocol.Error {
	return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"Traffic observation event is incomplete", protocol.Object{"kind": kind})
}

// waitReadyItem 是 ready 帧的 data。
type waitReadyItem struct {
	ItemType string `json:"itemType"`
	wait.Ready
}

// waitTrafficItem 是 wait 的 traffic stream item。
//
// `traffic` 只放与 search 相同的投影字段；`observation` 与 `itemType`、`traffic` 同级
// （COMMANDS §3.1）。锁定顺序、首次命中时间与最终求值描述的是本次观察，不是记录本身的事实，
// 所以不能嵌进 `traffic`。
type waitTrafficItem struct {
	ItemType    string                  `json:"itemType"`
	Traffic     projection.Item         `json:"traffic"`
	Observation observe.ItemObservation `json:"observation"`
}

// waitSummaryItem 是 wait 的唯一终态 summary item。
type waitSummaryItem struct {
	ItemType string          `json:"itemType"`
	Summary  observe.Summary `json:"summary"`
}

// newWaitTrafficItem 把一条终态记录投影成公开 item，并裁出 warning 聚合所需的标量事实。
func newWaitTrafficItem(
	event observe.Item,
	selection []projection.Field,
	origin any,
) (waitTrafficItem, capture.Capture) {
	record := event.Capture
	item := waitTrafficItem{
		ItemType: "traffic",
		Traffic: projection.Item{
			TrafficID:      record.TrafficID,
			Source:         origin,
			State:          record.State,
			Completeness:   record.Completeness,
			MetadataIssues: record.MetadataIssues,
			Selected:       projection.Project(record, selection),
		},
		Observation: event.Observation,
	}
	return item, warningFacts(record)
}

// waitFailureMeta 构造 failed end 的 meta：有界观察计数与已知 source。
//
// 失败路径不经过 summary，所以计数只能来自 Snapshot；R31 的 coverage reason 也只在这里补进
// source.coverage.reasonCodes（summary 路径已由状态机并入）。source 不可用时省略整个字段，不补造。
func waitFailureMeta(observation Observation) protocol.Object {
	snapshot := observation.Snapshot()
	summary := protocol.Object{"stats": snapshot.Stats}
	if len(snapshot.PendingTargetIDs) > 0 {
		summary["pendingTargetIds"] = snapshot.PendingTargetIDs
	}
	if snapshot.PendingCandidateCount > 0 {
		summary["pendingCandidateCount"] = snapshot.PendingCandidateCount
	}
	meta := protocol.Object{"observation": summary}
	if origin, ok := observation.Source(); ok {
		origin.Coverage.ReasonCodes = mergeReasonCodes(origin.Coverage.ReasonCodes, snapshot.CoverageReasons)
		meta["source"] = origin
	}
	return meta
}

// mergeReasonCodes 把观察侧追加的 coverage reason 合进基础列表。
//
// 只在缺失时追加并保持首次出现顺序：同一原因重复出现会让 coverage 看起来比实际缺口更多。
func mergeReasonCodes(base, extra []string) []string {
	out := append([]string(nil), base...)
	seen := make(map[string]bool, len(out))
	for _, code := range out {
		seen[code] = true
	}
	for _, code := range extra {
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	return out
}

// observerCounters 把观察入口计数与状态机快照折算成状态文件计数。
//
// Targets 用“锁定过的目标数 − 已交付数”而不是 pendingTargetIds 的长度：pending 列表本身有 100 条
// 上限，用它会让 count 上限 500 时的“当前目标数”少报。
func observerCounters(counters wait.Counters, snapshot observe.Snapshot) observers.Counters {
	targets := snapshot.Stats.SelectedTargets - snapshot.Stats.DeliveredTargets
	if targets < 0 {
		targets = 0
	}
	return observers.Counters{
		Polls:      counters.Polls,
		BytesRead:  counters.ReadBytes,
		DecodeMs:   counters.Decode.Milliseconds(),
		EvalMs:     counters.Eval.Milliseconds(),
		Candidates: snapshot.PendingCandidateCount,
		Targets:    targets,
		Delivered:  snapshot.Stats.DeliveredTargets,
	}
}

// waitReporter 定期把最新计数上报给观察者状态文件。
//
// Writer 自己每 5 s 落盘一次，但它只在 Update/SetPhase 被调用后才拿到新计数；这里按同一节奏
// 上报，保证 stats 看到的是当前轮询进度而不是 ready 时的零值。写入失败只记录下来，由结束路径决定
// 是否上报（观察循环自己会在同一轮或下一轮检测到 Session 故障并给出具体错误码）。
type waitReporter struct {
	writer   Observer
	interval time.Duration
	counts   func() observers.Counters
	stop     chan struct{}
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	failure  error
}

// startWaitReporter 启动上报循环，并同步上报一次当前计数。
//
// 首次上报放在启动 goroutine 之前：它让状态文件在 ready 之后立刻带上起点探针的计数，也让写文件
// 的真实故障在观察开始时就暴露，而不是等第一个 5 s 窗口。
func startWaitReporter(writer Observer, interval time.Duration, counts func() observers.Counters) *waitReporter {
	if interval <= 0 {
		interval = observers.DefaultWriteInterval
	}
	reporter := &waitReporter{
		writer:   writer,
		interval: interval,
		counts:   counts,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	reporter.report()
	go reporter.run()
	return reporter
}

// report 上报一次计数。
func (r *waitReporter) report() {
	r.record(r.writer.Update(r.counts()))
}

// record 记录第一次写入失败（后到的失败不覆盖先到的具体原因）。
func (r *waitReporter) record(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	if r.failure == nil {
		r.failure = err
	}
	r.mu.Unlock()
}

// run 是上报循环。
func (r *waitReporter) run() {
	defer close(r.done)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.report()
		}
	}
}

// close 停止上报循环并返回第一次写入失败；可重复调用。
func (r *waitReporter) close() error {
	r.once.Do(func() {
		close(r.stop)
		<-r.done
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failure
}

// observerWriteError 把观察者状态文件的写入失败折算成稳定错误。
//
// FenceError 的四种原因对应既有的 Session 稳定码，Agent 据此知道观察期间会话已经不可用；其它
// 写入失败（编码、原子写）是文件系统层的失败，复用 `SESSION_STATE_IO_FAILED` 的语义，不新造公共码。
func observerWriteError(err error) error {
	var fence *observers.FenceError
	if errors.As(err, &fence) {
		switch fence.Reason {
		case observers.FenceSessionNotRunning:
			return protocol.Wrap(err, protocol.CategoryOperational, session.CodeNotRunning,
				"Session was stopped before the observation could record its result",
				protocol.Object{"reason": fence.Reason})
		case observers.FenceIncarnationChanged:
			return protocol.Wrap(err, protocol.CategoryOperational, source.CodeSessionChanged,
				"Session was restarted while traffic was being observed",
				protocol.Object{"reason": fence.Reason})
		case observers.FenceSessionMissing:
			return protocol.Wrap(err, protocol.CategoryOperational, session.CodeNotFound,
				"Session disappeared while traffic was being observed",
				protocol.Object{"reason": fence.Reason})
		case observers.FenceStateUnreadable:
			return protocol.Wrap(err, protocol.CategoryOperational, session.CodeStateIOFailed,
				"Session state could not be read while observing",
				protocol.Object{"reason": fence.Reason})
		}
		return protocol.Wrap(err, protocol.CategoryOperational, session.CodeStateIOFailed,
			"Traffic observation state could not be recorded",
			protocol.Object{"reason": fence.Reason})
	}
	return protocol.Wrap(err, protocol.CategoryOperational, session.CodeStateIOFailed,
		"Traffic observation state file could not be written",
		protocol.Object{"reason": "observers-write"})
}

// renderWaitReadyText 渲染 ready 的 text 行。
//
// text 没有 start 帧，这一行就是“可以触发动作了”的唯一可见握手；因此它必须单独成行、包含
// observationId 与起点类型，便于 Agent 在日志里引用本次观察。
func renderWaitReadyText(ready wait.Ready) string {
	return fmt.Sprintf("Ready: watching new traffic in session %s (observation %s, boundary %s)\n",
		ready.SessionID, ready.ObservationID, ready.BoundaryKind)
}

// renderWaitTrafficText 渲染一条 traffic item 的 text 块。
//
// 头部与结尾与 search 同形状（Traffic/State/Source → 投影 → metadata 归因 → Completeness），
// 再补一行 observation：text 是人工阅读路径，选择序号与最终求值结果不能只存在于 NDJSON 里。
func renderWaitTrafficText(item waitTrafficItem) string {
	traffic := item.Traffic
	lines := []string{
		"Traffic: " + traffic.TrafficID,
		"State: " + string(traffic.State),
		sourceLine(traffic.Source),
	}
	lines = append(lines, traffictext.Selected(traffic.Selected)...)
	lines = append(lines, traffictext.MetadataIssues(traffic.MetadataIssues)...)
	lines = append(lines, fmt.Sprintf("Observation: selectionIndex=%d firstMatchedAt=%s finalFilterResult=%s",
		item.Observation.SelectionIndex, item.Observation.FirstMatchedAt,
		item.Observation.FinalFilterResult))
	lines = append(lines, completenessLine(traffic.Completeness))
	return strings.Join(lines, "\n") + "\n"
}

// renderWaitSummaryText 渲染 summary 的 text 块。
//
// 行集合固定：结束原因与计数、等待时长、有界 pending 事实、统计、source/coverage、completeness 与
// 过滤诊断。timeout 也是成功结束，因此 Where 行必须明确写出 reason=timeout，避免读者把 exit 0
// 当成“命中了一条”。
func renderWaitSummaryText(summary observe.Summary) string {
	lines := []string{
		"Wait: " + string(summary.Reason),
		fmt.Sprintf("Matched: %d/%d", summary.MatchedCount, summary.RequestedCount),
		fmt.Sprintf("Waited: %dms", summary.WaitedMs),
	}
	if len(summary.PendingTargetIDs) > 0 || summary.PendingCandidateCount > 0 {
		lines = append(lines, fmt.Sprintf("Pending: targets=%d candidates=%d (%s)",
			len(summary.PendingTargetIDs), summary.PendingCandidateCount,
			strings.Join(summary.PendingTargetIDs, ",")))
	}
	lines = append(lines,
		fmt.Sprintf("Stats: selectedTargets=%d deliveredTargets=%d tunnelsSkipped=%d",
			summary.Stats.SelectedTargets, summary.Stats.DeliveredTargets, summary.Stats.TunnelsSkipped),
		sourceLine(summary.Source),
		coverageLine(summary.Source.Coverage),
		completenessLine(summary.Completeness),
		diagnosticsLine(summary.FilterDiagnostics),
	)
	return strings.Join(lines, "\n") + "\n"
}
