// Package query 实现 `w2x session status` 与 `w2x session list` 这两个只读查询用例。
//
// 职责边界：
//   - 目标解析（复用 internal/session 的 positional > W2X_SESSION > attachment 优先级）；
//   - 把 durable state 投影成统一的 `SessionStatusItem`，并在 running 时做一次有界健康探测；
//   - list 的枚举、稳定排序、按条目隔离损坏、并发探测与空列表 next-step。
//
// 不负责：参数解析与输出装配（internal/commands/session）、持久状态 schema（internal/session）、
// 进程/控制 API 细节（internal/whistle/*）。
//
// 安全语义：查询路径不获取 mutation 锁、不写 state、不 reconcile journal、不 signal 进程、不修复
// Whistle。任何探测失败都只进入 health/warnings，不改变 durable 生命周期结论。
package query

import (
	"context"
	"errors"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/session/status"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// 与输入规格对齐的时间预算。数值固定，不因为条目数或重试叠加而放大。
const (
	// DefaultStatusProbeBudget 是 `session status` 单实例健康探测的总预算。
	DefaultStatusProbeBudget = 5 * time.Second
	// DefaultListItemProbeBudget 是 list 中单个 running Session 的探测预算。
	DefaultListItemProbeBudget = 2 * time.Second
	// DefaultListTotalProbeBudget 是 list 整个 live-probe 阶段的总预算。
	DefaultListTotalProbeBudget = 5 * time.Second
	// DefaultListProbeConcurrency 是 list 同时探测的 running Session 数量上限。
	DefaultListProbeConcurrency = 8
)

// OwnershipProver 是只读所有权证明端口。
//
// 生产实现是 provision.ProcAdapter（内部调用 proc.Adapter.ProveOwnership）。查询只读它给出的
// 结论，不因此获得任何 signal 或删除授权。
type OwnershipProver interface {
	// ProveOwnership 证明端口上的实例与计划属于同一 incarnation。
	ProveOwnership(ctx context.Context, p plan.Plan, client *control.Client) (proc.Ownership, *proc.ProofFailure)
}

// Limits 是查询的时间预算。
type Limits struct {
	// StatusProbe 是 status 单实例健康探测预算。
	StatusProbe time.Duration
	// ListItemProbe 是 list 单个 item 的探测预算。
	ListItemProbe time.Duration
	// ListTotalProbe 是 list 整个 live-probe 阶段的预算。
	ListTotalProbe time.Duration
	// ListProbeConcurrency 是 list 同时探测数量。
	ListProbeConcurrency int
	// StatsCPUWindow 是 `session stats` 两次 CPU 采样的间隔（即窗口长度）。
	StatsCPUWindow time.Duration
}

// DefaultLimits 返回生产预算。
func DefaultLimits() Limits {
	return Limits{
		StatusProbe:          DefaultStatusProbeBudget,
		ListItemProbe:        DefaultListItemProbeBudget,
		ListTotalProbe:       DefaultListTotalProbeBudget,
		ListProbeConcurrency: DefaultListProbeConcurrency,
		StatsCPUWindow:       DefaultStatsCPUWindow,
	}
}

// withDefaults 补齐零值。
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.StatusProbe <= 0 {
		l.StatusProbe = defaults.StatusProbe
	}
	if l.ListItemProbe <= 0 {
		l.ListItemProbe = defaults.ListItemProbe
	}
	if l.ListTotalProbe <= 0 {
		l.ListTotalProbe = defaults.ListTotalProbe
	}
	if l.ListProbeConcurrency <= 0 {
		l.ListProbeConcurrency = defaults.ListProbeConcurrency
	}
	if l.StatsCPUWindow <= 0 {
		l.StatsCPUWindow = defaults.StatsCPUWindow
	}
	return l
}

// AttachmentSnapshotter 是只读 attachment 注册表观察端口。
//
// 生产实现是 workspace.Discovery。查询只用它判断“某些 Session 的绑定此刻是否可证明”，绝不
// reconcile、不获取 mutation 锁、不写文件。
type AttachmentSnapshotter interface {
	// AttachmentSnapshot 返回请求 Session 中处于 pending 事务的集合。
	AttachmentSnapshot(sessionIDs []string) (workspace.Snapshot, error)
}

// Deps 是查询用例的全部外部依赖。
//
// 必填：Repository、Provision（计划重建与控制客户端）、Prover。其余字段为零值时补默认实现。
type Deps struct {
	// Paths 是 go-v1 状态布局。
	Paths storage.Paths
	// Repository 是 durable state 的读取入口。
	Repository *session.Repository
	// Provision 提供 PlanFromRun 与 control 客户端；必须由 provision.New 构造。
	Provision provision.Deps
	// Prover 是只读所有权证明端口。
	Prover OwnershipProver
	// LanURLs 重算当前局域网代理地址；默认 provision.LocalProxyURLs。
	LanURLs func(port int) []string
	// EnvLookup 读取 `W2X_SESSION`；默认不读任何环境变量。
	EnvLookup session.EnvLookup
	// Workspaces 是最近 workspace attachment 端口；默认总是“无”。
	Workspaces session.WorkspaceAttachments
	// Attachments 是只读 attachment 注册表观察端口；默认认为所有绑定都 stable。
	Attachments AttachmentSnapshotter
	// Receipts 是 kill 回执端口；默认总是“无”。
	Receipts session.KillReceipts
	// Identity 是进程身份端口；stats 用它判断观察者状态文件里的进程是否还活着。
	// 零值使用生产实现（`process.New`）。
	Identity process.Identity
	// Processes 是只读进程表采样端口；stats 用它统计 Whistle 进程树与 CPU/RSS。
	// 零值使用生产实现（`proc.PSSampler`）。
	Processes ProcessSampler
	// Sleep 是 stats 的 CPU 窗口等待；零值按 ctx 等待真实时间。
	//
	// 它单独注入是为了让单测用很短的窗口验证形状，而不是把 1 s 真实等待带进测试。
	Sleep func(ctx context.Context, d time.Duration) error
	// Limits 是探测预算。
	Limits Limits
}

// UseCase 是 status/list 的唯一编排入口。
type UseCase struct {
	deps     Deps
	resolver *session.Resolver
}

// New 校验必填依赖并补齐默认实现。
func New(deps Deps) (*UseCase, error) {
	if deps.Repository == nil {
		return nil, errors.New("session query: state repository is required")
	}
	// Provision 必须由 provision.New 构造（它补齐随机源、环境与 control 客户端的默认实现）。
	// 只用零值构造会在探测时 panic，因此这里 fail closed 而不是等到运行期。
	if deps.Provision.Paths.Root() == "" || deps.Provision.Process == nil {
		return nil, errors.New("session query: provisioned Whistle port is required")
	}
	if deps.Provision.Clock == nil || deps.Provision.ControlClient == nil ||
		deps.Provision.Environment == nil || deps.Provision.NewPluginSentinel == nil {
		return nil, errors.New("session query: provisioned Whistle dependencies are incomplete")
	}
	if deps.Prover == nil {
		return nil, errors.New("session query: ownership prover is required")
	}
	if deps.Paths.Root() == "" {
		deps.Paths = deps.Provision.Paths
	}
	if deps.LanURLs == nil {
		deps.LanURLs = provision.LocalProxyURLs
	}
	if deps.EnvLookup == nil {
		deps.EnvLookup = session.NoEnvironment
	}
	if deps.Workspaces == nil {
		deps.Workspaces = session.NoWorkspaceAttachments{}
	}
	if deps.Receipts == nil {
		deps.Receipts = session.NoKillReceipts{}
	}
	if deps.Identity == nil {
		deps.Identity = process.New(process.Options{})
	}
	if deps.Processes == nil {
		deps.Processes = &proc.PSSampler{}
	}
	if deps.Sleep == nil {
		deps.Sleep = sleepContext
	}
	deps.Limits = deps.Limits.withDefaults()
	resolver, err := session.NewResolver(session.ResolverOptions{
		Repository:  deps.Repository,
		Environment: deps.EnvLookup,
		Workspaces:  deps.Workspaces,
		Receipts:    deps.Receipts,
	})
	if err != nil {
		return nil, err
	}
	return &UseCase{deps: deps, resolver: resolver}, nil
}

// StatusInput 是 `session status` 的输入。
type StatusInput struct {
	// Session 是显式 positional selector；nil 表示按 W2X_SESSION / attachment 解析。
	Session *string
}

// StatusResult 是一次成功 status 查询的事实。
type StatusResult struct {
	// Data 是 `SessionStatusItem`。
	Data status.Item
}

// Status 执行一次只读状态查询。
//
// 成功只表示“查询完成”：running 的 unreachable/timeout/identity-mismatch/drifted 都是 exit 0 的
// 数据事实。目标不存在、state/schema 不可信、探测期间状态变得不可读才返回错误。
func (u *UseCase) Status(ctx context.Context, input StatusInput) (StatusResult, error) {
	target, err := u.resolver.Resolve(input.Session)
	if err != nil {
		return StatusResult{}, err
	}
	state := target.State
	// attachment 快照在健康探测之前完成：只读路径不能在“绑定是否可证明”未知时继续给出 verified。
	snapshot, err := u.attachmentSnapshot([]string{state.Identity().ID})
	if err != nil {
		return StatusResult{}, err
	}
	if snapshot.Pending(state.Identity().ID) {
		return StatusResult{}, attachmentRecoveryRequiredError(state.Identity().ID, snapshot.Reason)
	}
	stateChanged := false
	var health any = status.NotProbed()
	if running, ok := state.(*session.RunningState); ok {
		outcome := u.probeWithGeneration(ctx, running, probeFull, u.deps.Limits.StatusProbe)
		if outcome.Cancelled {
			return StatusResult{}, cancelledError(string(session.StatusRunning))
		}
		if outcome.Err != nil {
			return StatusResult{}, outcome.Err
		}
		if outcome.Missing {
			// 探测期间 state 消失：查询无法再证明任何 lifecycle，按“目标不存在”如实失败。
			return StatusResult{}, notFoundError(target.Selector)
		}
		health, state, stateChanged = outcome.Health, outcome.State, outcome.StateChanged
	}
	item, err := u.project(state, health, statusCommand, stateChanged)
	if err != nil {
		return StatusResult{}, err
	}
	return StatusResult{Data: item}, nil
}

// attachmentSnapshot 观察请求 Session 的 attachment 注册表状态。
//
// 没有注入端口时视为全部 stable：只有装配了真实 workspace.Discovery 的查询才能看到 pending 事务。
func (u *UseCase) attachmentSnapshot(sessionIDs []string) (workspace.Snapshot, error) {
	if u.deps.Attachments == nil {
		return workspace.Snapshot{}, nil
	}
	return u.deps.Attachments.AttachmentSnapshot(sessionIDs)
}

// attachmentRecoveryRequiredError 构造“attachment 事务未收敛”的稳定错误。
//
// 只读查询不 reconcile：它要求调用方先让下一条 mutation（attach/detach/new/kill）收敛事务。
func attachmentRecoveryRequiredError(sessionID, reason string) *protocol.Error {
	details := protocol.Object{"sessionId": sessionID}
	if reason != "" {
		details["reason"] = reason
	}
	return protocol.NewError(protocol.CategoryOperational, workspace.CodeRecoveryRequired,
		"A pending workspace attachment transaction must be reconciled before this session can be verified",
		details).WithHints(protocol.Hint{
		Code:    "SESSION_RETRY_AFTER_RECOVERY",
		Kind:    protocol.HintDiagnostic,
		Message: "Re-run the interrupted attach/detach/new/kill command; read-only queries never reconcile it.",
	})
}

// notFoundError 构造“目标不存在”的稳定错误。
//
// 它只在查询过程中 state 消失时使用；初始解析不到目标由 session.Resolver 自己报错。
func notFoundError(selector string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, session.CodeNotFound,
		"Session was not found", protocol.Object{"selector": selector})
}

// project 把任意 lifecycle 投影成 `SessionStatusItem`，并附加 item 级注解。
func (u *UseCase) project(state session.State, health any, command string, stateChanged bool) (status.Item, error) {
	statePath, err := u.deps.Repository.StatePath(state.Identity().ID)
	if err != nil {
		return status.Item{}, err
	}
	warnings, hints := annotations(state, health, command, stateChanged)
	switch typed := state.(type) {
	case *session.CreatingState:
		return status.FromCreating(typed, statePath, warnings, hints), nil
	case *session.StartingState:
		return status.FromStarting(typed, statePath, warnings, hints), nil
	case *session.RunningState:
		return status.FromRunningHealth(typed, statePath, health, warnings, hints), nil
	case *session.StoppingState:
		return status.FromStopping(typed, statePath, warnings, hints), nil
	case *session.StoppedState:
		return status.FromStoppedQuery(typed, statePath, warnings, hints), nil
	case *session.KillingState:
		return status.FromKilling(typed, statePath, warnings, hints), nil
	case *session.RecoveringNewState, *session.RecoveringStartState, *session.RecoveringStopState:
		return status.FromRecovering(state, statePath, warnings, hints), nil
	default:
		// State 是封闭 union，出现别的类型说明实现与 schema 不一致；不猜一个 lifecycle 继续。
		return status.Item{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Session lifecycle is not supported by this query", nil)
	}
}

// now 返回注入时钟的 canonical 时间串。
func (u *UseCase) now() string {
	clock := u.deps.Provision.Clock
	if clock == nil {
		clock = session.SystemClock{}
	}
	return session.FormatTimestamp(clock.Now())
}

// cancelledError 构造查询取消错误：取消不等于任何 Session 生命周期变化。
func cancelledError(lifecycle string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, protocol.CodeCancelled, "Command was cancelled",
		protocol.Object{"resultingLifecycle": lifecycle, "recoveryRequired": false})
}
