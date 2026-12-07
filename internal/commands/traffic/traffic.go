// Package traffic 注册 `traffic` 命令组读取 Whistle 当前保留缓存的 leaf：`search`、`detail`、
// `replay` 与观察入口 `wait`。
//
// 职责边界：本包只做 Cobra flag 适配、usage 校验顺序、有界 top-N、重放前完整性校验、投影选择与
// 输出 envelope 组装。目标解析、Session 准入/健康探测、按边界扫描、按 ID 读取 Whistle 缓存属于
// `internal/traffic/source`；过滤求值属于 `internal/traffic/filter`；规范化、完整性、投影与单 item
// 降级属于 `internal/traffic/{capture,projection,warnings,text}`；Composer HTTP 交互属于
// `internal/whistle/composer`。这里不重写这些语义，否则同一条记录会在不同命令下得到不同结论。
//
// 命令组约定（与 COMMANDS.md §1.3 一致）：`--round` 一律在命令层拒绝（TRAFFIC_ROUND_UNSUPPORTED），
// 所有 usage 错误都在 Session 准入之前报出，因此非法参数不会产生任何读取副作用。
package traffic

import (
	"context"
	"time"

	"github.com/spf13/cobra"

	"w2x/internal/app/trafficdeps"
	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/composer"
)

// CodeRoundUnsupported 是 traffic 命令出现 `--round` 时的稳定 usage 错误码。
//
// Round 只是规则激活账本，不再拥有独立流量源；必须明确拒绝，不能静默忽略参数或回退到
// Session 缓存后让 Agent 以为读的是 Round 流量（COMMANDS §1.3）。
const CodeRoundUnsupported = "TRAFFIC_ROUND_UNSUPPORTED"

// roundUnsupportedError 构造 `--round` 的 usage 错误。
//
// details 只给出选项名，不回显传入值：这里拒绝的是整个参数，不是某个非法 ID。
func roundUnsupportedError() error {
	return protocol.NewError(protocol.CategoryUsage, CodeRoundUnsupported,
		"Round traffic is not available: w2x reads the Session's retained Whistle cache",
		protocol.Object{"option": "--round"}).WithHints(protocol.Hint{
		Code:    "TRAFFIC_ROUND_STORE_REMOVED",
		Kind:    protocol.HintDiagnostic,
		Message: "Remove --round; Record rules still apply to live traffic while a Round is active.",
	})
}

// roundAwareArgs 让位置参数校验服从 `--round` 的优先级。
//
// 只要 `--round` 出现（包括没有位置参数或位置参数过多），第一个错误必须是带 diagnostic hint 的
// TRAFFIC_ROUND_UNSUPPORTED。Cobra 的 Args 阶段不会转发 error 自带的 hints，而且错误发生在
// handler 之前时 envelope 拿不到命令身份，所以这里放行到 handler 统一拒绝。search/detail/replay
// 共用这一份实现，避免三个命令对同一输入给出不同错误。
func roundAwareArgs(check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("round") {
			return nil
		}
		return check(cmd, args)
	}
}

// Reader 是 traffic 命令组需要的源层能力。
//
// search 用 Scan（全量扫描并按边界停止），detail 与 replay 用 Read（按 traffic-id 读取）；replay
// 在 POST 之前再用 Admit 复核 Session 健康与身份。生产实现是同一个 `*source.Reader`。三者共用同一次
// 注入端口，因此不会对同一个 Session 得出两种健康结论，也不会读到两代实例的缓存。
type Reader interface {
	// Scan 从缓存最旧处向新扫描，按边界停止并返回统计事实。
	Scan(ctx context.Context, options source.ScanOptions) (source.ScanResult, error)
	// Read 按 traffic-id 读取当前保留缓存里的一条记录。
	Read(ctx context.Context, trafficID string) (source.ReadResult, error)
	// Admit 重新完成一次 Session 准入并返回固定的运行实例快照。
	//
	// replay 用它做发送前的健康与身份复核：端口必须在 POST 之前重新证明属于同一个 running
	// 实例，否则上一代实例的端口可能已经被别的进程复用。
	Admit(ctx context.Context) (source.Run, error)
}

// Composer 是 replay 需要的 Composer 端口（生产实现是 *composer.Client）。
//
// 端口不做重试，也不吞掉 POST 之后的失败：调用方必须能区分“适配器限制”与“效果未知”。
type Composer interface {
	// Replay 发出一次重放请求并返回解析后的回包事实。
	Replay(ctx context.Context, request composer.Request) (composer.Result, error)
}

// ComposerFactory 为某个控制端口构造 Composer 端口。
//
// 端口来自本次 replay 发送前准入固定的运行快照，不能跨命令复用：复用可能把请求发到上一代实例
// 或另一个进程刚接管的端口。
type ComposerFactory func(port int) (Composer, error)

// 检查点 3 的 search 上限。数字全部是 ADR 0018 R25/R26 与 COMMANDS §3.1 的既定值，集中在这里
// 便于核对，不散落到处理逻辑里。
const (
	// SearchDefaultLimit 是 `--limit` 的默认值。
	SearchDefaultLimit = 50
	// SearchMaximumLimit 是 `--limit` 的上限；超过它属于 usage 错误，不 clamp。
	SearchMaximumLimit = 500
	// SearchMaxItems 是 JSON 聚合的 item 上限：最多 500 条 traffic 加一条 summary。
	SearchMaxItems = SearchMaximumLimit + 1
	// SearchMaxCollectionBytes 是 JSON 聚合 envelope 的字节上限。
	SearchMaxCollectionBytes = 64 * 1024 * 1024
	// SearchSummaryReserveBytes 是留给 summary item 与 envelope 外层（warnings/hints/meta）的余量。
	//
	// 保留投影的合计预算取 `SearchMaxCollectionBytes - SearchSummaryReserveBytes`：降级判断必须给
	// summary 留下空间，否则“刚好装下”的 traffic items 加上 summary 会撞上框架的
	// CLI_JSON_LIMIT_EXCEEDED，把一条成功的查询变成 usage 错误。
	SearchSummaryReserveBytes = 256 * 1024
	// SearchFilterBudget 是过滤求值的累计预算（5s，R26）。
	//
	// 它只累计过滤器真正求值的时间（读字段、大小写折叠、正则/子串匹配），由
	// `filter.EvaluationBudget` 按谓词计量；get-data 读取、JSON 解码、规范化与投影都不计，因此
	// 慢读取不会把合法查询变成 FILTER_EVALUATION_TIMEOUT。预算用尽时在下一个字段求值之前失败，
	// 最坏超出一个字段的求值时间，且不输出部分结果。search 没有整体墙钟上限：I/O 由 get-data
	// 适配器自己的超时档位约束。
	SearchFilterBudget = 5 * time.Second
)

// Limits 是 search 的预算设置。
//
// 生产必须用 `DefaultLimits()`；零值字段在 withDefaults 里补上默认值，避免“默认值只补在内部副本
// 上、真正取值还是零”的漏装配。
type Limits struct {
	// FilterBudget 是过滤求值的累计预算；必须为正。
	//
	// 计量口径是「过滤器真正在求值的时间」，不含本次扫描的 get-data 读取与规范化；不要把它实现
	// 成扫描开始时的墙钟截止，否则大正文的读取耗时会冒充求值超时。
	FilterBudget time.Duration
	// MaxItemBytes 是单条 traffic item 的字节上限。
	MaxItemBytes int
	// ProjectionBudgetBytes 是本次保留投影的合计字节上限；超出后剩余条目降级为 projection-limit。
	ProjectionBudgetBytes int
	// ReplayItemBytes 是 replay 输出 data 的单 item 预算；超出时省略 response 可选部分。
	//
	// 生产默认 16 MiB 与 query.itemBytes 一致。响应正文已先按 capture 的 3 MiB 上限裁剪，因此
	// 这个预算在真实回包上不可达；保留它是为了让未来更大的投影参数或注入上限仍能降级而不报
	// usage 错误。
	ReplayItemBytes int
}

// DefaultLimits 返回生产默认预算。
func DefaultLimits() Limits {
	return Limits{
		FilterBudget:          SearchFilterBudget,
		MaxItemBytes:          projection.DefaultItemBytes,
		ProjectionBudgetBytes: SearchMaxCollectionBytes - SearchSummaryReserveBytes,
		ReplayItemBytes:       projection.DefaultItemBytes,
	}
}

// withDefaults 补齐零值。
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.FilterBudget <= 0 {
		l.FilterBudget = defaults.FilterBudget
	}
	if l.MaxItemBytes <= 0 {
		l.MaxItemBytes = defaults.MaxItemBytes
	}
	if l.ProjectionBudgetBytes <= 0 {
		l.ProjectionBudgetBytes = defaults.ProjectionBudgetBytes
	}
	if l.ReplayItemBytes <= 0 {
		l.ReplayItemBytes = defaults.ReplayItemBytes
	}
	return l
}

// Deps 是 `traffic` 命令组的依赖注入点。
//
// Resolve/Wait 在全部 usage 校验之后才调用：非法 `--round`/`--limit`/`--count`/`--timeout`/
// `--select`/traffic-id/过滤表达式不会创建 get-data 客户端、不会探测 Whistle，也不会暴露“目标是哪个
// Session”。
type Deps struct {
	// Resolve 组装一次命令执行需要的源层入口（search/detail/replay）。
	//
	// 接收命令 ctx：装配出来的 Locker 把它当作锁等待的取消源，等待排队期间收到 SIGINT/SIGTERM
	// 会立即返回 CLI_COMMAND_CANCELLED。
	Resolve func(ctx context.Context) (Reader, error)
	// Composer 为 replay 的控制端口构造 Composer 端口；search/detail/wait 不使用。
	Composer ComposerFactory
	// Wait 组装观察入口（`traffic wait` 的源层）。
	Wait func(ctx context.Context) (WaitEntry, error)
	// Observers 注册 `traffic wait` 的观察者状态文件写入端。
	Observers ObserverRegistrar
	// Limits 是 search/replay 的预算与容量设置。
	Limits Limits
	// ObserverInterval 是观察者计数上报周期；0 表示 observers.DefaultWriteInterval。
	ObserverInterval time.Duration
	// RegexStats 为正则专项统计新建记录器；nil 表示不统计。
	//
	// distribution 产物必须是 nil：sink 只在 personal 构建里链接，这里也只在 personal 的
	// flavorTrafficDeps 钩子里赋值。search/wait 每次命令调用新建一个记录器，退出前 flush 一次。
	RegexStats RegexStatsFactory
}

// DefaultDeps 返回生产依赖。
func DefaultDeps() Deps {
	return Deps{
		Resolve:   defaultReader,
		Composer:  defaultComposer,
		Wait:      defaultWaitEntry,
		Observers: defaultObserverRegistrar,
		Limits:    DefaultLimits(),
	}
}

// defaultReader 用生产装配构造源层入口。
//
// `trafficdeps.Reader()` 复用 configdeps 的目标解析、state 仓库与 lifecycle 健康探测链，因此 traffic
// 与 rules/record 对“目标是哪个 Session”“这个实例是否健康”不会得出两种答案。
func defaultReader(ctx context.Context) (Reader, error) {
	reader, err := trafficdeps.Reader(ctx)
	if err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic reader is not available", nil)
	}
	return reader, nil
}

// defaultComposer 用生产装配构造 Composer 端口。
//
// 每次 replay 都新建客户端：控制端口来自本次发送前准入的快照，跨命令复用连接会把重放发给上一代
// 实例。
func defaultComposer(port int) (Composer, error) {
	client, err := trafficdeps.Composer(port)
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Whistle Composer client is not available", nil)
	}
	return client, nil
}

// defaultWaitEntry 用生产装配构造观察入口。
//
// `trafficdeps.WaitEntry()` 与 search/detail 共用同一套目标解析、state 仓库与健康探测链，因此观察
// 期间的接管判断和查询命令不会对同一个 Session 给出两种结论。
func defaultWaitEntry(ctx context.Context) (WaitEntry, error) {
	entry, err := trafficdeps.WaitEntry(ctx)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic wait entry is not available", nil)
	}
	return waitEntryAdapter{entry: entry}, nil
}

// defaultObserverRegistrar 用生产装配注册观察者状态文件。
//
// 观察者文件写在 `<home>/.w2x/go-v1/runtime/observers/<sessionUUID>/`，与 `session stats` 读取的是
// 同一份布局；这里不重新推导路径，也不重新生成 observationId。
func defaultObserverRegistrar(
	ctx context.Context,
	sessionID, incarnation, observationID string,
) (Observer, error) {
	writer, err := trafficdeps.RegisterObserver(ctx, sessionID, incarnation, observationID)
	if err != nil {
		return nil, err
	}
	if writer == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic observer state writer is not available", nil)
	}
	return writer, nil
}

// Group 返回 `traffic` 命令组的帮助说明。
func Group() cli.Group {
	return cli.Group{Path: []string{"traffic"}, Short: "Read traffic retained in a Session's Whistle cache"}
}

// Modules 返回 `traffic` 命令组已实现的全部 leaf。
//
// 生产入口（`cmd/w2x`）与集成测试共用这一份列表：命令组只注册一次，避免测试手写命令树时漏注册
// 某个 leaf 或给出与生产不同的分组。
func Modules(deps Deps) []cli.Module {
	return []cli.Module{
		SearchModule(deps),
		DetailModule(deps),
		ReplayModule(deps),
		WaitModule(deps),
	}
}
