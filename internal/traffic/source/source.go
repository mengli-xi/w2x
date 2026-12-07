// Package source 是 `traffic search/detail/replay` 共用的读取源层。
//
// 职责：
//   - 目标解析：与 rules/values/record 命令同一规则（`W2X_SESSION` > 最近 workspace
//     attachment），直接复用 `session.Resolver` 的生产实现，不另写一份；
//   - 准入：Session 必须 running 且通过一次完整健康探测（`lifecycle.EnsureHealthy` 的所有权
//     证明链），不发明第二份“健康”定义；
//   - 扫描：按 Whistle cache 的 startTime cursor 从最旧处向新翻页，读到固定边界或下推扫描的
//     当时末尾就停；cursor 被清理时按契约续读并把缺口记进 coverage；
//   - 按 ID 读取：detail/replay 用 `ids=<id>` 读单条记录；
//   - source DTO（kind/sessionId/sourceEpoch/读取区间/coverage）与过滤器字段接线。
//
// 不负责：命令参数解析、过滤求值、top-N、投影与输出 envelope（WP5–WP7），也不累积全部记录：
// 扫描只把逐条规范化结果交给调用方回调，由调用方决定保留什么。
package source

import (
	"context"
	"errors"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/whistle/getdata"
)

// Targets 是 ambient 目标解析端口。
//
// 生产实现是 `*definition.AmbientTargets`（`W2X_SESSION` > 最近 workspace attachment，都没有
// 时 `SESSION_TARGET_REQUIRED`）；traffic 命令没有 session positional selector，因此这里不带参数。
type Targets interface {
	// Resolve 解析目标 Session；失败时返回可直接输出的稳定错误。
	Resolve() (*session.Target, error)
}

// States 是 Session durable state 的只读端口。
//
// 只读是刻意的：traffic 查询不改 state、不修配置、不重启代理。生产实现是 `*session.Repository`。
type States interface {
	// ReadState 返回该 UUID 的 state；不存在返回 (nil, nil)。
	ReadState(sessionID string) (session.State, error)
}

// Runtime 是运行实例健康端口。
//
// 它只回答“这个 running Session 现在是否通过完整健康探测”；生产实现复用
// `lifecycle.UseCase.EnsureHealthy`，因此 traffic 与 `record stop`/`session status` 对同一个实例
// 不会得出两种结论。
type Runtime interface {
	// EnsureHealthy 返回 nil 表示实例身份与核心能力可用；否则返回可直接返回给调用方的稳定错误。
	EnsureHealthy(ctx context.Context, sessionID string) error
}

// Clock 提供可注入的当前时刻，用于 source DTO 的 readStartedAt/readEndedAt。
type Clock interface {
	// Now 返回当前时刻。
	Now() time.Time
}

// GetData 是只读 get-data 端口（生产实现是 `*getdata.Client`）。
//
// 用接口而不是具体类型，单测可以完全离线地驱动分页、清理与错误分支，不依赖沙箱能否绑定端口。
type GetData interface {
	// Do 执行一次查询；请求已由 getdata.New*Request 校验过形状。
	Do(ctx context.Context, request getdata.Request) (*getdata.Response, error)
}

// ClientFactory 为某个控制端口构造 get-data 端口。
//
// 每个命令只解析一次端口并构造一次客户端：端口来自准入时固定的运行实例快照，不能在扫描中途
// 重新解析，否则会悄悄换到一个新实例的缓存上。
type ClientFactory func(port int) (GetData, error)

// Limits 是源层的容量与页大小设置。
//
// PageSize 是单页 count（Whistle 上限 100）；PageBudgetMargin 是发现预算的余量页数：预算按记录
// 条数计（3 × reqCacheSize + 余量），余量在这里折算成“PageBudgetMargin × PageSize 条”，只用于覆盖
// 扫描期间的并发写入。Capture 是规范化上限，生产必须用 `capture.DefaultLimits()`，否则过滤读到的
// 字节与投影能输出的字节会不一致。
type Limits struct {
	// PageSize 是单页请求的 count；必须落在 1..100。
	PageSize int
	// PageBudgetMargin 是发现预算余量的页数：实际折算成 PageBudgetMargin × PageSize 条记录。
	PageBudgetMargin int
	// Capture 是规范化上限。
	Capture capture.Limits
}

// DefaultLimits 返回生产默认设置。
func DefaultLimits() Limits {
	return Limits{
		PageSize:         getdata.MaxDiscoverCount,
		PageBudgetMargin: 10,
		Capture:          capture.DefaultLimits(),
	}
}

// withDefaults 补齐零值：调用方只关心单项时不必重复默认值。
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.PageSize <= 0 {
		l.PageSize = defaults.PageSize
	}
	if l.PageSize > getdata.MaxDiscoverCount {
		l.PageSize = getdata.MaxDiscoverCount
	}
	if l.PageBudgetMargin <= 0 {
		l.PageBudgetMargin = defaults.PageBudgetMargin
	}
	if l.Capture.Metadata.ShortStringBytes <= 0 {
		l.Capture = defaults.Capture
	}
	return l
}

// Deps 是源层的全部外部依赖。
//
// 全部必填：生产装配在 `internal/app/trafficdeps`；这里不提供隐式默认实现，避免“默认值只补在
// 内部副本上、生产装配为 nil”的漏装配再次发生。
type Deps struct {
	// Targets 解析 ambient 目标。
	Targets Targets
	// States 读取 durable state（准入与源换代复核）。
	States States
	// Runtime 提供完整健康探测。
	Runtime Runtime
	// GetData 为控制端口构造 get-data 端口。
	GetData ClientFactory
	// Clock 提供 source DTO 的时间戳。
	Clock Clock
	// Limits 是页大小与规范化上限。
	Limits Limits
}

// Reader 读取一个 ambient Session 的 Whistle 缓存。
//
// 它不含会话级别的可变状态：每次 Admit/Scan/Read 都重新解析目标与运行实例，因此同一个 Reader 可以
// 被多次调用复用，也不会把上一次的 incarnation 带进下一次读取。
type Reader struct {
	deps Deps
}

// New 校验必填依赖并补齐 Limits 默认值。
func New(deps Deps) (*Reader, error) {
	if deps.Targets == nil {
		return nil, errors.New("traffic source: ambient target resolver is required")
	}
	if deps.States == nil {
		return nil, errors.New("traffic source: session state reader is required")
	}
	if deps.Runtime == nil {
		return nil, errors.New("traffic source: session runtime probe is required")
	}
	if deps.GetData == nil {
		return nil, errors.New("traffic source: get-data client factory is required")
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	deps.Limits = deps.Limits.withDefaults()
	return &Reader{deps: deps}, nil
}

// Run 是一次准入之后固定的运行实例快照。
//
// 它是本次读取的唯一授权来源：控制端口、incarnation 与 reqCacheSize 都来自同一次 state 读取；
// 读取结束后再用同一份 sessionId/incarnation 复核，不把两代实例的记录混在一个结果里。
type Run struct {
	// SessionID 是目标 Session UUID。
	SessionID string
	// Incarnation 是本次运行代次（sourceEpoch），不是身份 nonce。
	Incarnation string
	// Port 是 control API 端口。
	Port int
	// ReqCacheSize 是本次运行冻结的 Whistle 请求缓存清理阈值。
	ReqCacheSize int
}

// Admit 解析目标并完成一次完整健康探测，返回固定的运行实例快照。
//
// 调用顺序要求：命令层的 usage 校验（过滤语法、select、limit、`--round` 等）必须先完成，再调用
// 本方法。它不是参数校验器，也不能在被调用后改写命令输出形状。
//
// 非 running 返回 `SESSION_NOT_RUNNING`（与 rules/values/record 一致）；running 但无法证明
// 所有权/身份/能力时返回 `EnsureHealthy` 的稳定错误（例如 `SESSION_RUNNING_UNHEALTHY`）。探测期间
// 发生换代时有界重试一次，仍不稳定则返回 `SESSION_CHANGED`：不能拿 A 代的健康结论去读 B 代的缓存。
func (r *Reader) Admit(ctx context.Context) (Run, error) {
	target, err := r.deps.Targets.Resolve()
	if err != nil {
		return Run{}, err
	}
	expected, ok := target.State.(*session.RunningState)
	if !ok {
		return Run{}, sessionNotRunningError(target.State.Identity().ID, target.State.Lifecycle())
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			// 上一次探测期间 state 已经换代：重新读一次，确认新实例仍在 running 再探测。
			latest, readErr := r.readRunning(expected.ID)
			if readErr != nil {
				return Run{}, readErr
			}
			expected = latest
		}
		if err := r.deps.Runtime.EnsureHealthy(ctx, expected.ID); err != nil {
			return Run{}, err
		}
		latest, readErr := r.readRunning(expected.ID)
		if readErr != nil {
			return Run{}, readErr
		}
		if latest.CurrentRun.IncarnationID == expected.CurrentRun.IncarnationID {
			return newRun(latest), nil
		}
		if attempt >= 1 {
			return Run{}, sessionChangedError(expected.ID, expected.CurrentRun.IncarnationID)
		}
	}
}

// readRunning 读取并确认目标是 running。
func (r *Reader) readRunning(sessionID string) (*session.RunningState, error) {
	state, err := r.deps.States.ReadState(sessionID)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, protocol.NewError(protocol.CategoryOperational, session.CodeNotFound,
			"Session was not found", protocol.Object{"sessionId": sessionID})
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		return nil, sessionNotRunningError(sessionID, state.Lifecycle())
	}
	return running, nil
}

// ensureSameRun 在读完之后复核源没有换代。
//
// 只有 incarnation 变化才算换代：revision 会因无关的 state 写入（例如 Round 指针）递增，把 revision
// 也当换代会让正常读取随机失败。state 消失或不再是 running 同样是换代：本次读到的记录已经不属于任何
// 可证明的运行实例。
func (r *Reader) ensureSameRun(cited Run) error {
	state, err := r.deps.States.ReadState(cited.SessionID)
	if err != nil {
		return err
	}
	if state == nil {
		return sessionChangedError(cited.SessionID, cited.Incarnation)
	}
	running, ok := state.(*session.RunningState)
	if !ok || running.CurrentRun.IncarnationID != cited.Incarnation {
		return sessionChangedError(cited.SessionID, cited.Incarnation)
	}
	return nil
}

// newRun 把 running state 折算成固定快照。
//
// ReqCacheSize 取冻结的 `--req-cache-size`；旧 state 没有这个字段时退回 Whistle 自己的最小值
// （600，lib/util/data-server.js 的钳位下限），让发现预算仍随实例配置变化，而不是写死一个条数。
func newRun(running *session.RunningState) Run {
	size := running.LaunchIntent.RequestCache.Size
	if size <= 0 {
		size = session.MinRequestCacheSize
	}
	return Run{
		SessionID:    running.ID,
		Incarnation:  running.CurrentRun.IncarnationID,
		Port:         running.CurrentRun.Proxy.Port,
		ReqCacheSize: size,
	}
}

// client 为快照的控制端口构造 get-data 端口。
func (r *Reader) client(run Run) (GetData, error) {
	if run.Port <= 0 {
		// running state 没有控制端口说明 durable 身份不可信：不能退回默认端口或上一次的端口。
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Running Session has no control port", protocol.Object{"sessionId": run.SessionID})
	}
	client, err := r.deps.GetData(run.Port)
	if err != nil {
		return nil, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Whistle get-data client could not be initialized", nil)
	}
	if client == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Whistle get-data client factory returned nil", nil)
	}
	return client, nil
}

// now 返回当前时刻。
func (r *Reader) now() time.Time { return r.deps.Clock.Now() }
