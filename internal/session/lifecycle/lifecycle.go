// Package lifecycle 实现 `w2x session stop` 与 `w2x session start` 用例。
//
// 职责边界：
//   - 目标解析（显式 UUID/name > W2X_SESSION > 最近 workspace attachment，后者当前总是“无”）；
//   - session mutation 锁、lifecycle CAS、stopping/starting 检查点推进与 needs-recovery 收敛；
//   - stop 的所有权证明、进程停止、incarnation artifact 清理与 stopped 发布；
//   - start 的端口选择、candidate 启动（复用 internal/session/provision）、running 发布与失败回滚。
//
// 不负责：命令行解析与输出装配（internal/commands/session）、candidate 的底层握手/清理细节
// （internal/session/provision）、kill/attach/detach/list/status、Rules/Values/Record 与 Round。
//
// 本包不读取环境变量（`W2X_SESSION` 通过注入的 EnvLookup 读取）、不读取系统时间（通过注入的
// Clock）、不直接执行平台命令：进程身份、控制客户端、端口探测与随机源都由调用方注入。
package lifecycle

import (
	"context"
	"errors"
	"time"

	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// Locks 是 session mutation 锁的窄端口（与 `session new` 共用同一实现）。
type Locks = provision.Locks

// Attachments 是 workspace attachment 事务端口。
//
// start/stop 不实现 attachment 事务，只做两件事：按 ambient 目标解析前先 reconcile 既有 journal；
// 持有 session 锁后检查 pending journal 是否涉及本 UUID，涉及则释放并重试（禁止 `session lock →
// attachments lock` 的嵌套）。
type Attachments interface {
	// Reconcile 收敛既有 pending journal；返回是否真的收敛了一条。
	Reconcile(operationID string) (bool, error)
	// PendingInvolves 判断 pending journal 是否涉及该 Session。
	PendingInvolves(sessionID string) (bool, error)
}

// noAttachments 是“没有 attachment 子系统”的默认实现。
//
// 它让 lifecycle 在没有 attachment 依赖的测试里仍可工作；生产装配必须注入真实实现。
type noAttachments struct{}

// Reconcile 总是返回 false。
func (noAttachments) Reconcile(string) (bool, error) { return false, nil }

// PendingInvolves 总是返回 false。
func (noAttachments) PendingInvolves(string) (bool, error) { return false, nil }

// WhistleProcess 是 start/stop 需要的 Whistle 进程与控制端口。
//
// 它比 candidate 装配多一个只读的 ProveOwnership：stop 在写 stopping 之前必须先证明所有权，
// 证明失败时保持 running 且零副作用。生产实现是 provision.ProcAdapter。
type WhistleProcess interface {
	provision.WhistleProcess
	// ProveOwnership 证明端口上的实例与计划属于同一 incarnation（只读）。
	ProveOwnership(ctx context.Context, p plan.Plan, client *control.Client) (proc.Ownership, *proc.ProofFailure)
}

// Limits 是 start/stop 的时间预算。
type Limits struct {
	// StartDeadline 是所有 candidate、spawn、preflight 共用的启动预算。
	StartDeadline time.Duration
	// RollbackDeadline 是启动失败清理的独立预算。
	RollbackDeadline time.Duration
	// StopDeadline 是 stop 的单调准入预算（所有权证明之外的停止动作）。
	StopDeadline time.Duration
	// MetadataPollInterval 是等待 Starting metadata 的初始轮询间隔。
	MetadataPollInterval time.Duration
	// ProbeTimeout 是单次只读 control 探测的硬上限。
	ProbeTimeout time.Duration
	// ProofDeadline 是一次复合只读探测（证明链或健康探测）的总预算。
	ProofDeadline time.Duration
}

// DefaultLimits 返回生产时间预算。
//
// start 的 30 秒与回滚 15 秒直接引用 provision 的默认值，避免两个命令对同一 candidate 生命周期
// 使用不同数字；stop 的 15 秒来自契约 §3.1 的 stop admission budget。
func DefaultLimits() Limits {
	base := provision.DefaultLimits()
	return Limits{
		StartDeadline:        base.StartDeadline,
		RollbackDeadline:     base.RollbackDeadline,
		StopDeadline:         15 * time.Second,
		MetadataPollInterval: base.MetadataPollInterval,
		ProbeTimeout:         base.ProbeTimeout,
		ProofDeadline:        5 * time.Second,
	}
}

// withDefaults 补齐零值。
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.StartDeadline <= 0 {
		l.StartDeadline = defaults.StartDeadline
	}
	if l.RollbackDeadline <= 0 {
		l.RollbackDeadline = defaults.RollbackDeadline
	}
	if l.StopDeadline <= 0 {
		l.StopDeadline = defaults.StopDeadline
	}
	if l.MetadataPollInterval <= 0 {
		l.MetadataPollInterval = defaults.MetadataPollInterval
	}
	if l.ProbeTimeout <= 0 {
		l.ProbeTimeout = defaults.ProbeTimeout
	}
	if l.ProofDeadline <= 0 {
		l.ProofDeadline = defaults.ProofDeadline
	}
	return l
}

// Deps 是 start/stop 的全部外部依赖。
//
// 必填：Paths、Repository、Locks、Process、Identity。其余字段为零值时由 New 补默认实现。
type Deps struct {
	// IdentityWait 注入身份重读退避；nil 使用可取消 timer。
	IdentityWait func(context.Context, time.Duration) bool
	// Paths 是 <HOME>/.w2x/go-v1 布局。
	Paths storage.Paths
	// Repository 是 session state 的持久化入口。
	Repository *session.Repository
	// Locks 是 mutation 锁端口。
	Locks Locks
	// Process 是 Whistle 进程与控制端口。
	Process WhistleProcess
	// Identity 观察 PID 的 birth token。
	Identity process.Identity
	// Clock 提供状态时间戳；默认系统时钟。
	Clock session.Clock
	// Installation 解析当前可用的 Whistle/Node 安装；默认 install.Resolve(install.DefaultDeps())。
	Installation func(ctx context.Context) (install.Installation, error)
	// ControlClient 构造本地 control 客户端；默认 control.New。
	ControlClient func(port int) (*control.Client, error)
	// IsPortAvailable 探测端口是否可绑定；默认 proc.IsPortAvailable。
	IsPortAvailable func(port int) (bool, error)
	// AllocatePort 分配自动端口；默认 proc.AllocatePort。
	AllocatePort func() (int, error)
	// LanURLs 返回本机局域网代理 URL 快照；默认探测网卡。
	LanURLs func(port int) []string
	// Environment 返回调用方环境副本；默认 os.Environ。
	Environment func() []string
	// NewCandidateID 生成 candidate 标识；默认随机 hex。
	NewCandidateID func() (string, error)
	// NewIdentityNonce 生成 identity nonce；默认 crypto/rand。
	NewIdentityNonce func() (string, error)
	// NewPluginSentinel 生成 disabled 模式 sentinel；默认 crypto/rand。
	NewPluginSentinel func() (string, error)
	// EnvLookup 读取 `W2X_SESSION`；默认不读任何环境变量。
	EnvLookup session.EnvLookup
	// Workspaces 是最近 workspace attachment 端口；默认总是“无”。
	Workspaces session.WorkspaceAttachments
	// Attachments 是 attachment 事务端口；默认无（相当于没有 attachment 子系统）。
	Attachments Attachments
	// Receipts 是 kill 回执端口；默认总是“无”。
	Receipts session.KillReceipts
	// NewUUID 生成 lowercase UUID v4；默认 session.NewUUIDv4。
	NewUUID func() (string, error)
	// Rules 是 Session Rules/Values 的物化端口（start 的 known-pending 收敛与 --rebuild-rules）。
	//
	// nil 时 New 用 Paths/Locks/ControlClient 构造生产实现；测试注入 fake，避免单测读写真实 Whistle
	// managed list。
	Rules materialize.Port
	// Limits 是 start/stop 时间预算。
	Limits Limits
}

// UseCase 是 start/stop 的唯一编排入口。
type UseCase struct {
	deps     Deps
	prov     provision.Deps
	resolver *session.Resolver
}

// New 校验必填依赖并补齐默认实现。
func New(deps Deps) (*UseCase, error) {
	if deps.Paths.Root() == "" {
		return nil, errors.New("session lifecycle: storage paths are required")
	}
	if deps.Repository == nil {
		return nil, errors.New("session lifecycle: state repository is required")
	}
	if deps.Locks == nil {
		return nil, errors.New("session lifecycle: locks are required")
	}
	if deps.Process == nil {
		return nil, errors.New("session lifecycle: Whistle process port is required")
	}
	if deps.Identity == nil {
		return nil, errors.New("session lifecycle: process identity is required")
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	if deps.LanURLs == nil {
		deps.LanURLs = provision.LocalProxyURLs
	}
	if deps.NewUUID == nil {
		deps.NewUUID = session.NewUUIDv4
	}
	if deps.EnvLookup == nil {
		deps.EnvLookup = session.NoEnvironment
	}
	if deps.Attachments == nil {
		deps.Attachments = noAttachments{}
	}
	if deps.ControlClient == nil {
		// stop/start 自己也直接构造 control 客户端（所有权证明、健康探测），不能只靠 provision 内部补默认值，
		// 否则生产装配不注入时这里是 nil，第一次探测就 panic。
		deps.ControlClient = control.New
	}
	deps.Limits = deps.Limits.withDefaults()
	if deps.Rules == nil {
		// 生产装配默认：真实配置仓库 + 真实 materializer。测试必须显式注入 fake；这里的默认值让生产
		// 装配不会出现“只有 fake 才有 Rules”的缺口。
		rulesStore, err := store.New(store.Options{Paths: deps.Paths, Locks: deps.Locks})
		if err != nil {
			return nil, err
		}
		rules, err := materialize.New(materialize.Deps{
			Store:  rulesStore,
			Client: deps.ControlClient,
			Clock:  deps.Clock,
		})
		if err != nil {
			return nil, err
		}
		deps.Rules = rules
	}
	prov, err := provision.New(provision.Deps{
		Paths:             deps.Paths,
		Process:           deps.Process,
		Identity:          deps.Identity,
		IdentityWait:      deps.IdentityWait,
		Clock:             deps.Clock,
		Installation:      deps.Installation,
		AllocatePort:      deps.AllocatePort,
		IsPortAvailable:   deps.IsPortAvailable,
		ControlClient:     deps.ControlClient,
		Environment:       deps.Environment,
		NewCandidateID:    deps.NewCandidateID,
		NewIdentityNonce:  deps.NewIdentityNonce,
		NewPluginSentinel: deps.NewPluginSentinel,
		Limits: provision.Limits{
			StartDeadline:        deps.Limits.StartDeadline,
			RollbackDeadline:     deps.Limits.RollbackDeadline,
			MetadataPollInterval: deps.Limits.MetadataPollInterval,
			ProbeTimeout:         deps.Limits.ProbeTimeout,
		},
	})
	if err != nil {
		return nil, err
	}
	resolver, err := session.NewResolver(session.ResolverOptions{
		Repository:  deps.Repository,
		Environment: deps.EnvLookup,
		Workspaces:  deps.Workspaces,
		Receipts:    deps.Receipts,
	})
	if err != nil {
		return nil, err
	}
	return &UseCase{deps: deps, prov: prov, resolver: resolver}, nil
}

// Result 是一次成功 start/stop 的事实。
//
// 公开 DTO 由 Project 生成；这里只带 durable 结论与对外注解。
type Result struct {
	// State 是本次结果的状态（running 或 stopped）。
	State session.State
	// StatePath 是 state 文件绝对路径。
	StatePath string
	// Changed 表示本次调用写入了新的 lifecycle 事实。
	Changed bool
	// Recovered 表示本次调用收敛了上一次中断的操作。
	Recovered bool
	// PreviousLifecycle 是操作/收敛前的 lifecycle。
	PreviousLifecycle *session.Status
	// Warnings 是成功但非致命的诊断。
	Warnings []protocol.Warning
	// Health 覆盖 running 结果的健康投影；nil 时用 durable 运行快照。
	Health *HealthProjection
}

// HealthProjection 是本次观察到的 running 健康事实。
type HealthProjection struct {
	// ObservedAt 是观察时间。
	ObservedAt string
	// Version 是观察到的 Whistle 版本。
	Version string
	// BindHost 是观察到的监听地址。
	BindHost string
	// Port 是观察到的监听端口。
	Port int
	// LanURLs 是观察到的局域网地址。
	LanURLs []string
}

// resolveTarget 按显式 positional > W2X_SESSION > 最近 attachment 解析目标。
func (u *UseCase) resolveTarget(explicit *string) (*session.Target, error) {
	return u.resolver.Resolve(explicit)
}

// resolveAndLock 解析目标并取得 session 锁，同时保持 attachment journal 的一致性。
//
// 规则：ambient 解析（没有显式 selector）前先 reconcile pending journal；取得 session 锁后若
// 发现新的 pending journal 涉及本 UUID，释放锁、reconcile 并重新解析（有界 3 次）。当前一个
// writer 无法 non-blocking 取得我们持有的 session 锁，因此锁内不会出现新的、涉及本 UUID 的
// journal——除非它是我们取锁之前发布的。
func (u *UseCase) resolveAndLock(
	explicit *string,
	operation lock.Operation,
	operationID string,
) (*session.Target, *lock.Handle, []protocol.Warning, error) {
	warnings := []protocol.Warning{}
	if explicit == nil {
		recovered, err := u.deps.Attachments.Reconcile(operationID)
		if err != nil {
			return nil, nil, nil, err
		}
		if recovered {
			warnings = append(warnings, warning(WarningAttachmentRecovered,
				"Recovered a previous workspace attachment transaction before resolving the target.", nil))
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		target, err := u.resolveTarget(explicit)
		if err != nil {
			return nil, nil, nil, err
		}
		sessionID := target.State.Identity().ID
		handle, err := u.acquireSessionLock(sessionID, operation, operationID)
		if err != nil {
			return nil, nil, nil, withLifecycle(err, target.State.Lifecycle(),
				target.State.Lifecycle() == session.StatusNeedsRecovery)
		}
		involved, pendingErr := u.deps.Attachments.PendingInvolves(sessionID)
		if pendingErr != nil {
			_ = u.deps.Locks.Release(handle)
			return nil, nil, nil, pendingErr
		}
		if !involved {
			return target, handle, warnings, nil
		}
		warnings = append(warnings, u.release(handle)...)
		recovered, reconcileErr := u.deps.Attachments.Reconcile(operationID)
		if reconcileErr != nil {
			return nil, nil, nil, reconcileErr
		}
		if recovered {
			warnings = append(warnings, warning(WarningAttachmentRecovered,
				"Recovered a workspace attachment transaction that involved this session.", nil))
		}
	}
	return nil, nil, nil, operational(lock.CodeLocked,
		"A workspace attachment transaction kept involving this session; retry the command",
		protocol.Object{"reasonCode": "ATTACHMENT_TRANSACTION_BUSY"})
}

// release 释放锁并把失败降级为 warning（用于重试路径）。
func (u *UseCase) release(handle *lock.Handle) []protocol.Warning {
	result := u.deps.Locks.Release(handle)
	if result.Released {
		return nil
	}
	return []protocol.Warning{warning(CodeLockReleaseFailed,
		"Session mutation lock could not be released safely.",
		protocol.Object{"reasonCode": string(result.Reason)})}
}

// acquireSessionLock 取得目标 Session 的 mutation 锁。
func (u *UseCase) acquireSessionLock(sessionID string, operation lock.Operation, operationID string) (*lock.Handle, error) {
	return u.deps.Locks.Acquire(storage.SessionLockResource(sessionID), operation, operationID)
}

// requireState 读取目标 state；不存在时返回 SESSION_NOT_FOUND。
func (u *UseCase) requireState(sessionID string) (session.State, error) {
	state, err := u.deps.Repository.ReadState(sessionID)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, protocol.NewError(protocol.CategoryOperational, session.CodeNotFound,
			"Session was not found", protocol.Object{"sessionId": sessionID})
	}
	return state, nil
}

// statePath 返回 state 文件绝对路径。
func (u *UseCase) statePath(sessionID string) (string, error) {
	return u.deps.Repository.StatePath(sessionID)
}

// cas 执行一次 revision CAS，并把 revision/updatedAt 推进。
func (u *UseCase) cas(handle *lock.Handle, previous session.State, next session.State) error {
	return u.deps.Repository.CompareAndSwapState(handle, previous.Identity().Revision, next)
}

// nextMeta 返回推进后的共享身份：revision +1、updatedAt 不回退。
func (u *UseCase) nextMeta(meta session.Meta) session.Meta {
	meta.Revision++
	stamp := session.FormatTimestamp(u.deps.Clock.Now())
	if stamp < meta.UpdatedAt {
		stamp = meta.UpdatedAt
	}
	meta.UpdatedAt = stamp
	return meta
}

// now 返回注入时钟的 canonical 时间串。
func (u *UseCase) now() string { return session.FormatTimestamp(u.deps.Clock.Now()) }

// maxStamp 返回两个 canonical 时间串中较大的一个。
func maxStamp(left, right string) string {
	if left > right {
		return left
	}
	return right
}

// warning 构造一条 warning，details 为空时不输出。
func warning(code, message string, details protocol.Object) protocol.Warning {
	item := protocol.Warning{Code: code, Message: message}
	if len(details) > 0 {
		item.Details = details
	}
	return item
}

// operational 构造带安全 details 的 operational 错误。
func operational(code, message string, details protocol.Object) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, code, message, details)
}

// cancelled 构造 CLI_COMMAND_CANCELLED 并附带已完成的 lifecycle 事实。
func cancelled(resultingLifecycle string, recoveryRequired bool) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeCancelled, "Command was cancelled",
		protocol.Object{"resultingLifecycle": resultingLifecycle, "recoveryRequired": recoveryRequired})
}

// isCancelled 判断 ctx 是否已被取消。
func isCancelled(ctx context.Context) bool { return ctx.Err() != nil }

// releaseAfterSuccess 释放锁；失败降级为 warning（成功结果不能被锁清理问题伪装成失败）。
func (u *UseCase) releaseAfterSuccess(handle *lock.Handle, result *Result) {
	release := u.deps.Locks.Release(handle)
	if !release.Released {
		result.Warnings = append(result.Warnings, warning(CodeLockReleaseFailed,
			"The session lifecycle change succeeded, but its mutation lock could not be released safely.",
			protocol.Object{"reasonCode": string(release.Reason)}))
	}
}

// releaseAfterFailure 释放锁并保留原始失败原因。
//
// 锁释放失败是次生失败：不能覆盖更早的 root cause，只作为 details 附加。
func (u *UseCase) releaseAfterFailure(handle *lock.Handle, primary error) error {
	release := u.deps.Locks.Release(handle)
	if release.Released {
		return primary
	}
	pe := protocol.FromError(primary)
	if pe != nil {
		pe.Details["unreleasedLock"] = "session"
		pe.Details["lockReleaseReason"] = string(release.Reason)
	}
	return primary
}

// ProcAdapter 把 internal/whistle/proc 组合成 start/stop 需要的进程端口。
type ProcAdapter = provision.ProcAdapter
