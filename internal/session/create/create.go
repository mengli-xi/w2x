// Package create 实现 `w2x session new` 用例：把输入预检、name 预留、candidate 启动握手、
// running 发布和失败回滚组织成一次可恢复的创建事务。
//
// 它不解析命令行（internal/commands/session 负责 pflag 与输出投影的装配），不实现 session
// start/stop/kill/attach，也不读取环境变量或系统时间：安装解析、状态仓库、锁、进程适配器、
// 时钟与随机源全部由调用方注入，因此单测不需要真实 Whistle、真实 HOME 或真实进程身份。
//
// candidate 的启动计划、checkpoint 顺序、握手/能力 preflight 与失败清理由
// internal/session/provision 提供，`session start` 使用同一份实现；本包只负责 creating 状态机、
// name 预留与创建失败时“删除 creating state 或进入 needs-recovery”的策略。
//
// 本包包含 initial workspace attachment 的创建侧收尾：preflight 通过后用单次 CAS 发布
// `running + creationCommit: auto-attach-pending`，随后依次执行 new-commit 事务、name
// reserved→active 与 marker clear（见 docs/session-new.md §11）。
// attachment 事务本身由 internal/session/attach 提供，本包不实现 journal。
package create

import (
	"context"
	"errors"
	"time"

	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
)

// 本包对外发布或复用的稳定错误码。
//
// 与 candidate 装配相关的 code（端口、握手、start、rollback 依赖的底层码）由 provision 定义：
// 创建与重启必须给出同一个机器可读码。这里只补充 `session new` 自己产生的语义。
const (
	// CodeAlreadyExists 表示同名 Session 已存在（running/stopped 等非 creating 状态）。
	CodeAlreadyExists = "SESSION_ALREADY_EXISTS"
	// CodeNeedsRecovery 表示同名 Session 有未收敛的残留，必须先恢复/kill。
	CodeNeedsRecovery = "SESSION_NEEDS_RECOVERY"
	// CodeNewRetryConflict 表示同名残留创建使用不同的规范化输入，不能当作 retry。
	CodeNewRetryConflict = "SESSION_NEW_RETRY_CONFLICT"
	// CodePortInvalid 表示显式 port 不是 1..65535 的十进制整数。
	CodePortInvalid = "SESSION_PORT_INVALID"
	// CodeRequestCacheInvalid 表示 --req-cache-size 不在 600..10000。
	CodeRequestCacheInvalid = "SESSION_REQ_CACHE_SIZE_INVALID"
	// CodePluginInvalid 表示 plugin 形式非法，或请求的 protocol 数量超过 state schema 上限。
	//
	// 与 plan 的 plugin 校验共用同一个机器可读码：Agent 不需要区分“名字非法”和“数量过多”，
	// 两者都是用法错误。
	CodePluginInvalid = "SESSION_PLUGIN_INVALID"
	// CodeRollbackIncomplete 表示创建失败且至少一个 residual 未能证明清理完成。
	CodeRollbackIncomplete = "SESSION_ROLLBACK_INCOMPLETE"
	// CodeKillInProgress 表示同名 Session 仍有未完成的 kill audit，不能生成新 UUID。
	CodeKillInProgress = session.CodeKillInProgress
	// CodeAutoAttachFailed 表示 Session 已健康 running，但初始 workspace attachment 无法完成。
	CodeAutoAttachFailed = attach.CodeAutoAttachFailed

	// 以下 code 由 provision 定义，这里以别名保留 create 的公共 API。
	//
	// CodePortInUse 表示用户显式指定的端口已被占用。
	CodePortInUse = provision.CodePortInUse
	// CodePortAllocationFailed 表示自动端口的全部 candidate 都在 ownership 前碰撞。
	CodePortAllocationFailed = provision.CodePortAllocationFailed
	// CodePortProbeFailed 表示端口探测本身失败。
	CodePortProbeFailed = provision.CodePortProbeFailed
	// CodeStartFailed 表示 w2 start 调用失败或非零退出，或托管进程在端口归属证明之后自行退出。
	CodeStartFailed = provision.CodeStartFailed
	// CodeStartTimeout 表示共享启动 deadline 内没有完成 ready。
	CodeStartTimeout = provision.CodeStartTimeout
	// CodeIdentityMismatch 表示 identity nonce 无法精确读回，或 metadata 与计划不符。
	CodeIdentityMismatch = provision.CodeIdentityMismatch
	// CodeAPIIncompatible 表示 control API 或最小响应结构不兼容。
	CodeAPIIncompatible = provision.CodeAPIIncompatible
	// CodeCapabilityUnavailable 表示 capture/multiple-choice/rules/baseline 效果不满足。
	CodeCapabilityUnavailable = provision.CodeCapabilityUnavailable
	// CodePluginUnavailable 表示请求的 allowlist plugin 未发现或被禁用。
	CodePluginUnavailable = provision.CodePluginUnavailable
	// CodeVersionUnsupported 表示已建立 port ownership，但版本与冻结安装不符。
	CodeVersionUnsupported = provision.CodeVersionUnsupported
	// CodeCancelled 与框架的取消错误码一致。
	CodeCancelled = provision.CodeCancelled
	// CodeLockReleaseFailed 与 lock 包的释放失败码一致。
	CodeLockReleaseFailed = provision.CodeLockReleaseFailed
	// CodeProcessIdentityUnavailable 与 lock 包的进程身份不可用码一致。
	CodeProcessIdentityUnavailable = provision.CodeProcessIdentityUnavailable
)

// 创建阶段的稳定名称，进入 error details 的 `stage` 字段。
const (
	stageLock         = "lock"
	stagePrepareState = "prepare-state"
	stageAllocatePort = "allocate-port"
	stageSpawn        = "spawn"
	stageIdentity     = "identity"
	stagePreflight    = "preflight"
	stagePersistReady = "persist-ready"
	stageRollback     = "rollback"
)

// 创建流程新增 warning 的稳定 code。
const (
	// warningTemporaryConfigRetained 表示 running 已发布，但 generated config 未能删除。
	warningTemporaryConfigRetained = "SESSION_TEMP_CONFIG_RETAINED"
	// warningStaleAttemptRecovered 表示本次 new 收敛了上一次中断的 candidate。
	warningStaleAttemptRecovered = "SESSION_STALE_ATTEMPT_RECOVERED"
	// warningLockReleaseFailed 表示 Session 已经可用，但 mutation 锁未能确认释放。
	warningLockReleaseFailed = lock.CodeReleaseFailed
)

// Input 是 `session new` 的原始输入。
//
// 字符串选项保持原样（不 trim、不折叠大小写），由 validateInput 统一判定；`GlobalPlugins` 为
// false 表示命令行给了 `--no-global-plugins`。空串本身不是“未指定”的证据：`--port=` 也会产生空串，
// 因此数字选项必须同时用 Provided 标记区分“没给”和“给了空值”。
type Input struct {
	// Profiles 按命令行顺序保存 selector，NoDefaultProfile 跳过两级自动 default。
	Profiles         []string
	NoDefaultProfile bool
	// Name 是必填的 session name。
	Name string
	// Port 是显式端口原文；空串且 PortProvided 为 false 表示自动分配。
	Port string
	// PortProvided 表示调用方显式给了 --port（即使值为空串）。
	PortProvided bool
	// RequestCacheSize 是 --req-cache-size 原文；空串且 RequestCacheSizeProvided 为 false 表示默认值。
	RequestCacheSize string
	// RequestCacheSizeProvided 表示调用方显式给了 --req-cache-size（即使值为空串）。
	RequestCacheSizeProvided bool
	// Plugins 是重复的 --plugin 原始值。
	Plugins []string
	// GlobalPlugins 表示是否允许全局 plugins。
	GlobalPlugins bool
}

// Limits 是创建流程的时间预算，与 candidate 装配共用同一份定义。
type Limits = provision.Limits

// DefaultLimits 返回生产时间预算。
func DefaultLimits() Limits { return provision.DefaultLimits() }

// Locks 是 name/session mutation 锁的窄端口。
type Locks = provision.Locks

// WhistleProcess 是创建流程需要的 Whistle 进程与控制端口。
type WhistleProcess = provision.WhistleProcess

// ProcAdapter 把 internal/whistle/proc 组合成 WhistleProcess。
type ProcAdapter = provision.ProcAdapter

// Deps 是创建用例的全部外部依赖。
//
// 必填：Paths、Repository、Locks、Process、Identity。其余字段为零值时由 New 补生产默认实现；
// 测试只覆盖自己关心的部分。
type Deps struct {
	// Profiles 读取并预检选中的文件；nil 使用 Paths.Home 与当前 cwd，只读且不启动 Whistle。
	Profiles func(context.Context, []string, bool) (*session.ProfileSelection, store.InitialContent, error)
	// IdentityWait 注入身份重读退避；nil 使用可取消 timer。
	IdentityWait func(context.Context, time.Duration) bool
	// Paths 是 <HOME>/.w2x/go-v1 布局。
	Paths storage.Paths
	// Repository 是 session state 与 name 索引的持久化入口。
	Repository *session.Repository
	// Locks 是 mutation 锁端口。
	Locks Locks
	// Process 是 Whistle 进程与控制端口。
	Process WhistleProcess
	// Identity 观察 API PID 的 birth token；running 持久化它供后续 recovery 判断进程是否已退出。
	Identity process.Identity
	// Clock 提供状态时间戳；默认系统时钟。
	Clock session.Clock
	// Installation 解析冻结的 Whistle/Node 安装；默认 install.Resolve(install.DefaultDeps())。
	Installation func(ctx context.Context) (install.Installation, error)
	// AllocatePort 分配自动端口；默认 proc.AllocatePort。
	AllocatePort func() (int, error)
	// IsPortAvailable 探测显式端口；默认 proc.IsPortAvailable。
	IsPortAvailable func(port int) (bool, error)
	// ControlClient 构造本地 control 客户端；默认 control.New。
	ControlClient func(port int) (*control.Client, error)
	// Attachments 是 workspace attachment 服务：规划 canonical autoAttachPlan，并在 running 发布后
	// 完成 new-commit 事务、name 激活与 marker 清除。
	//
	// 生产装配必须注入；nil 只在“仅验证输入预检”的测试里出现——创建一旦进入 side effect 就会
	// 明确失败，而不是伪造一个没有 workspace 归属的成功。
	Attachments *attach.Service
	// Environment 返回调用方环境副本；默认 os.Environ。
	Environment func() []string
	// LanURLs 返回本机局域网代理 URL 快照；默认探测网卡。
	LanURLs func(port int) []string
	// NewUUID 生成 lowercase UUID v4；默认 session.NewUUIDv4。
	NewUUID func() (string, error)
	// NewCandidateID 生成安全 candidate 标识；默认随机 hex。
	NewCandidateID func() (string, error)
	// NewStorageSuffix 生成 16-byte random 的 32 位 hex；默认 crypto/rand。
	NewStorageSuffix func() (string, error)
	// NewIdentityNonce 生成 32-byte random base64url；默认 crypto/rand。
	NewIdentityNonce func() (string, error)
	// NewPluginSentinel 生成 disabled 模式使用的不可命中 sentinel；默认 crypto/rand。
	NewPluginSentinel func() (string, error)
	// KillReceipts 查询同名的未完成 kill 回执；nil 表示跳过该检查（没有回执存储的环境）。
	KillReceipts session.KillReceiptNames
	// Rules 是 Session Rules/Values 的物化端口（初始 revision/HEAD 与 HTTPS 基线）。
	//
	// nil 时 New 用 Paths/Locks/ControlClient 构造生产实现；测试注入 fake 以免在单元测试里读写真实
	// Whistle managed list。握手本身不再写任何 list，因此创建流程必须显式完成 bootstrap。
	Rules materialize.Port
	// Limits 是启动/回滚时间预算。
	Limits Limits
}

// UseCase 是 `session new` 的唯一编排入口。
type UseCase struct {
	deps Deps
	prov provision.Deps
}

// New 补齐默认依赖并校验必填项。
func New(deps Deps) (*UseCase, error) {
	if deps.Paths.Root() == "" {
		return nil, errors.New("session create: storage paths are required")
	}
	if deps.Repository == nil {
		return nil, errors.New("session create: state repository is required")
	}
	if deps.Locks == nil {
		return nil, errors.New("session create: locks are required")
	}
	if deps.Process == nil {
		return nil, errors.New("session create: Whistle process port is required")
	}
	if deps.Identity == nil {
		return nil, errors.New("session create: process identity is required")
	}
	if deps.Profiles == nil {
		deps.Profiles = func(ctx context.Context, selectors []string, noDefault bool) (*session.ProfileSelection, store.InitialContent, error) {
			return resolveProfiles(ctx, deps.Paths.Home(), selectors, noDefault)
		}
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
	if deps.ControlClient == nil {
		deps.ControlClient = control.New
	}
	if deps.Rules == nil {
		// 生产装配默认：真实配置仓库 + 真实 materializer。两者都必须在这里补齐，避免“默认值只补在
		// 内部副本上、生产装配为 nil”那类缺陷。
		rulesStore, err := store.New(store.Options{Paths: deps.Paths, Locks: deps.Locks})
		if err != nil {
			return nil, err
		}
		rules, err := materialize.New(materialize.Deps{Store: rulesStore, Client: deps.ControlClient, Clock: deps.Clock})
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
		NewStorageSuffix:  deps.NewStorageSuffix,
		NewIdentityNonce:  deps.NewIdentityNonce,
		NewPluginSentinel: deps.NewPluginSentinel,
		Limits:            deps.Limits,
	})
	if err != nil {
		return nil, err
	}
	return &UseCase{deps: deps, prov: prov}, nil
}

// Result 是一次成功创建的事实。
//
// 它只描述已发布 running 的 Session；公开 DTO 由 Project 生成，不在这里拼输出。
type Result struct {
	// State 是已发布的 running state。
	State *session.RunningState
	// StatePath 是 running state 的绝对路径。
	StatePath string
	// Changed 在本命令成功时为 true：本次调用确实发布了新的 running 实例。
	Changed bool
	// Recovered 表示本次调用收敛了上一次中断的创建（stale candidate 或 reserved-only 崩溃窗口）。
	Recovered bool
	// PreviousLifecycle 是收敛前的 lifecycle；没有旧状态时为 nil。
	PreviousLifecycle *session.Status
	// Warnings 是成功但非致命的诊断（锁释放失败、name 未激活等）。
	Warnings []protocol.Warning
}

// Run 执行一次 `session new`。
//
// 顺序固定：纯输入预检 → profile 文件/聚合预检（只读）→ 安装解析（只读）→ name 锁预留 → 初始 creating state 写后重读 →
// 释放 name 锁 → UUID session 锁下推进 candidate → 单次 CAS 发布 running → 释放 session 锁 →
// name 锁下把记录推进到 active。任何失败都在返回前完成有界清理，或显式留下 needs-recovery。
func (u *UseCase) Run(ctx context.Context, input Input) (Result, error) {
	validated, err := validateInput(input)
	if err != nil {
		return Result{}, err
	}
	if err := u.loadProfiles(ctx, input, &validated); err != nil {
		return Result{}, err
	}
	if u.deps.Attachments == nil {
		return Result{}, internalError("Workspace attachment service is not available")
	}
	installation, err := u.prov.Installation(ctx)
	if err != nil {
		return Result{}, err
	}
	operationID, err := u.deps.NewUUID()
	if err != nil {
		return Result{}, internalError("Operation ID could not be generated")
	}
	run := &runner{
		deps:         u.deps,
		prov:         u.prov,
		input:        validated,
		installation: installation,
		operationID:  operationID,
		stage:        stageLock,
		warnings:     []protocol.Warning{},
	}
	return run.execute(ctx)
}

// internalError 构造不泄露内部细节的 internal 错误。
func internalError(message string) *protocol.Error {
	return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, message, nil)
}

// cancelledError 构造 CLI_COMMAND_CANCELLED；取消不等于停止 Session。
func cancelledError() *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeCancelled, "Command was cancelled", nil)
}

// operationalError 构造带安全 details 的 operational 错误。
func operationalError(code, message string, details protocol.Object) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, code, message, details)
}

// wrapError 保留已知稳定错误，把未知错误折叠成 internal 错误。
func wrapError(err error) error {
	if err == nil {
		return nil
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe
	}
	if errors.Is(err, context.Canceled) {
		return cancelledError()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return operationalError(CodeStartTimeout, "Whistle did not become ready before the startup deadline", nil)
	}
	return protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
}

// describe 把任意错误折算成稳定的对外错误，供 priorError 与 details 使用。
func describe(err error) *protocol.Error {
	pe := protocol.FromError(wrapError(err))
	if pe == nil {
		pe = internalError("Internal error")
	}
	return pe
}
