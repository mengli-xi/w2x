// Package configdeps 是 `w2x rules`、`w2x values` 与 `w2x record` 的生产装配根。
//
// 三个命令组共用同一份 go-v1 布局、同一把 Session 锁、同一个 canonical store、同一个物化器与同一个
// workspace discovery：任何一处另建一套都会让“规则命令看到的 Session”和 lifecycle 命令看到的不一致。
//
// 它只做构造与注入，不包含业务逻辑，也不解析 CLI 参数。
package configdeps

import (
	"context"
	"os"

	"w2x/internal/config/definition"
	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/killstore"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/proc"
)

// Default 组装生产依赖：HOME 来自进程环境，`W2X_SESSION` 来自 os.LookupEnv。
//
// ctx 是命令级取消源，作为锁等待的取消信号注入 Locker：变更命令排队超过预算之前，SIGINT/SIGTERM
// 必须能立即打断等待并返回 CLI_COMMAND_CANCELLED。
func Default(ctx context.Context) (definition.Deps, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return definition.Deps{}, protocol.NewError(protocol.CategoryOperational, install.CodeHomeInvalid,
			"User home directory could not be determined", nil)
	}
	return New(ctx, home, os.LookupEnv)
}

// Shared 是 go-v1 布局下与 Session state 直接相关的共享只读依赖。
//
// 需要直接看 state 文件或 kill 回执的命令（例如检查点 4 的观察入口 `traffic wait`）用它拿到与
// rules/values/record 完全相同的仓库、回执与进程身份实例：另建一套构造会让两边对“这个 UUID 现在
// 是什么状态”得出不同结论。
type Shared struct {
	// Paths 是 go-v1 状态布局。
	Paths storage.Paths
	// Locks 是 Session mutation 锁（只读命令只用它构造仓库与回执存储，不获取锁）。
	Locks *lock.Locker
	// Repository 是 state 文件仓库，除 ReadState 外还提供 StatePath。
	Repository *session.Repository
	// Receipts 是 kill 回执存储。
	Receipts *killstore.Store
	// Identity 是 PID birth identity 观察端口。
	Identity process.Identity
}

// NewShared 构造共享只读依赖。
//
// 它只做构造：不读 state、不探测 Whistle、不写任何文件。`New` 在它的基础上继续组装
// definition.Deps，因此两条路径看到同一份 Paths/Repository/Receipts/Identity。
func NewShared(ctx context.Context, home string) (Shared, error) {
	paths, err := storage.NewPaths(home)
	if err != nil {
		return Shared{}, homeError()
	}
	locker, err := lock.New(lock.Options{
		Paths: paths,
		// 命令层统一给锁等待设预算与取消源：各命令不再自己定义重试常量，也不会漏掉取消。
		WaitBudget:  lock.DefaultWaitBudget,
		WaitContext: ctx,
	})
	if err != nil {
		return Shared{}, internalError("Session lock could not be initialized", err)
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locker})
	if err != nil {
		return Shared{}, internalError("Session repository could not be initialized", err)
	}
	identity := process.New(process.Options{})
	receipts, err := killstore.NewStore(killstore.Options{
		Paths: paths, Locks: locker, Clock: session.SystemClock{}, Identity: identity,
	})
	if err != nil {
		return Shared{}, internalError("Kill receipt store could not be initialized", err)
	}
	return Shared{
		Paths:      paths,
		Locks:      locker,
		Repository: repository,
		Receipts:   receipts,
		Identity:   identity,
	}, nil
}

// New 在给定的 HOME 与环境变量读取端口上组装依赖。
//
// 参数化 HOME 与 lookup 让测试可以完全隔离：真实 `~/.w2x`、`~/.WhistleAppData` 与真实进程环境都不
// 参与，也不需要启动 Whistle（只读命令与离线 mutation 完全本地）。
func New(ctx context.Context, home string, envLookup session.EnvLookup) (definition.Deps, error) {
	shared, err := NewShared(ctx, home)
	if err != nil {
		return definition.Deps{}, err
	}
	return newDeps(shared, envLookup)
}

// newDeps 在已构造好的共享只读依赖上组装 definition.Deps。
func newDeps(shared Shared, envLookup session.EnvLookup) (definition.Deps, error) {
	paths, locker, repository, identity, receipts := shared.Paths, shared.Locks,
		shared.Repository, shared.Identity, shared.Receipts
	configStore, err := store.New(store.Options{Paths: paths, Locks: locker})
	if err != nil {
		return definition.Deps{}, internalError("Session Rules/Values store could not be initialized", err)
	}
	// 显式注入 control 客户端：物化器不能在运行期依赖构造默认值，生产装配漏注入过去曾直接 panic。
	materializer, err := materialize.New(materialize.Deps{
		Store: configStore, Client: control.New, Clock: session.SystemClock{},
	})
	if err != nil {
		return definition.Deps{}, internalError("Session Rules materializer could not be initialized", err)
	}
	bindings, err := workspace.NewRepository(paths)
	if err != nil {
		return definition.Deps{}, internalError("Workspace binding repository could not be initialized", err)
	}
	registry, err := workspace.NewRegistry(paths)
	if err != nil {
		return definition.Deps{}, internalError("Attachment transaction registry could not be initialized", err)
	}
	discovery, err := workspace.NewDiscovery(workspace.OSIdentity{}, bindings, registry)
	if err != nil {
		return definition.Deps{}, internalError("Workspace discovery could not be initialized", err)
	}
	attachments, err := attach.NewService(attach.Deps{
		Paths:      paths,
		Repository: repository,
		Locks:      locker,
		Bindings:   bindings,
		Registry:   registry,
		Identity:   workspace.OSIdentity{},
		Clock:      session.SystemClock{},
	})
	if err != nil {
		return definition.Deps{}, internalError("Workspace attachment service could not be initialized", err)
	}
	resolver, err := session.NewResolver(session.ResolverOptions{
		Repository:  repository,
		Environment: envLookup,
		Workspaces:  discovery,
		Receipts:    receipts,
	})
	if err != nil {
		return definition.Deps{}, internalError("Session target resolver could not be initialized", err)
	}
	// Round lifecycle 的健康探测与“进程已消失”判据必须与 session start/stop 同源：为此装配一个
	// 只用于这两个只读方法的 lifecycle UseCase，而不是在 config 层再写一套探测。
	runtimeFacts, err := newRuntimeFacts(paths, repository, locker, identity)
	if err != nil {
		return definition.Deps{}, err
	}
	return definition.Deps{
		States:       repository,
		Locks:        locker,
		Store:        configStore,
		Materializer: materializer,
		Runtime:      runtimeFacts,
		Targets:      definition.NewAmbientTargets(resolver, attachments),
		Clock:        session.SystemClock{},
		NewUUID:      session.NewUUIDv4,
		Files:        definition.OSFiles{},
		Limits:       definition.DefaultLimits(),
	}, nil
}

// runtimeFacts 用 lifecycle 的探测链实现 definition.Runtime。
//
// 它不注册命令、不启动/停止任何进程：EnsureHealthy 只做只读证明，ProvenGone 只做只读身份比较。
type runtimeFacts struct {
	useCase *lifecycle.UseCase
}

// EnsureHealthy 见 definition.Runtime。
func (r *runtimeFacts) EnsureHealthy(ctx context.Context, sessionID string) error {
	return r.useCase.EnsureHealthy(ctx, sessionID)
}

// ProvenGone 见 definition.Runtime。
func (r *runtimeFacts) ProvenGone(ctx context.Context, run session.CurrentRun) (bool, error) {
	return r.useCase.ProvenGone(ctx, run)
}

// newRuntimeFacts 构造只读运行实例事实端口。
func newRuntimeFacts(
	paths storage.Paths,
	repository *session.Repository,
	locker *lock.Locker,
	identity process.Identity,
) (*runtimeFacts, error) {
	// 这里不单独构造 provision：lifecycle.New 会用同一份 Paths/Process/Identity/Clock 建出自己的
	// provision 实例，之前那次构造的返回值被丢弃，只会在失败时报一句与真实用途不符的装配错误。
	adapter := proc.New(proc.Options{})
	useCase, err := lifecycle.New(lifecycle.Deps{
		Paths:      paths,
		Repository: repository,
		Locks:      locker,
		Process:    lifecycle.ProcAdapter{Adapter: adapter},
		Identity:   identity,
		Clock:      session.SystemClock{},
		// 显式注入 control 客户端：生产装配漏注入曾直接 panic。
		ControlClient: control.New,
		Limits:        lifecycle.DefaultLimits(),
	})
	if err != nil {
		return nil, internalError("Session runtime probe could not be initialized", err)
	}
	return &runtimeFacts{useCase: useCase}, nil
}

// homeError 复用 install 的 WHISTLE_HOME_INVALID 语义。
func homeError() error {
	return protocol.NewError(protocol.CategoryOperational, install.CodeHomeInvalid,
		"Session state paths could not be derived from the user home directory", nil)
}

// internalError 把装配失败折算成稳定的 internal 错误。
func internalError(message string, err error) error {
	return protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal, message, nil)
}
