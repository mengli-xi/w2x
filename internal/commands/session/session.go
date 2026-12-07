// Package session 注册 `session` 命令组以及本包已经实现的 leaf。
//
// 目前实现 `session new`、`session start`、`session stop`、`session attach`、`session detach`、
// `session kill`、`session list` 与 `session status`：不注册任何未实现的入口（也不注册 public
// recover），避免帮助文本承诺不存在的命令。`session status --wait` 按 ADR 0016 推迟，没有注册。
//
// 命令层只做 pflag 适配与输出投影：输入语义校验、锁序、candidate 状态机、回滚、准入证明与公开
// DTO 都在 internal/session/create、internal/session/lifecycle、internal/session/kill 与
// internal/session/attach；只读查询在 internal/session/query。
package session

import (
	"context"
	"os"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/config/materialize"
	configstore "w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/create"
	"w2x/internal/session/kill"
	"w2x/internal/session/killstore"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/provision"
	"w2x/internal/session/query"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/proc"
)

// dataVersion 是 `session.new/start/stop/status/list` 的输出形状版本。
//
// 这些命令共用同一个 `SessionStatusItem` 投影；首次发布的 DTO 就不包含 Collector/第二缓存字段，
// 数据版本固定为 2。
const dataVersion = 2

// maxItemBytes 是单个 SessionStatusItem 的 UTF-8 上限（契约 §7：status/list 统一 256 KiB）。
//
// 它是投影字段 cap 之后的 defense-in-depth：正常投影远小于该值，超限说明实现遗漏了某个字段 cap。
const maxItemBytes = 256 * 1024

// listCollection 是 `session list` 的 JSON 聚合策略（契约 §7 固定值）。
//
// maxItems 与 maxBytes 任一超限都返回 CLI_JSON_LIMIT_EXCEEDED，不允许输出被截断却声称完整的数组。
var listCollection = cli.CollectionPolicy{
	MaxItems:  256,
	MaxBytes:  4 * 1024 * 1024,
	EmptyText: "No w2x sessions.",
}

// Group 返回 `session` 命令组的帮助说明。
func Group() cli.Group {
	return cli.Group{
		Path:  []string{"session"},
		Short: "Create and manage w2x-managed Whistle sessions",
	}
}

// Deps 是命令层注入点。
//
// Resolve/ResolveLifecycle 在参数解析成功后才调用：help、未知选项与非法 name 都不会
// 创建状态目录或访问进程。测试注入 fake 以在不启动真实 Whistle 的情况下覆盖 CLI 输出契约。
type Deps struct {
	// Resolve 组装一次 `session new` 需要的依赖。
	Resolve func(ctx context.Context) (create.Deps, error)
	// ResolveLifecycle 组装一次 `session start/stop` 需要的依赖。
	ResolveLifecycle func(ctx context.Context) (lifecycle.Deps, error)
	// ResolveKill 组装一次 `session kill` 需要的依赖。
	ResolveKill func(ctx context.Context) (kill.Deps, error)
	// ResolveAttach 组装一次 `session attach/detach` 需要的依赖。
	ResolveAttach func(ctx context.Context) (attach.Deps, error)
	// ResolveQuery 组装一次只读 `session status/list` 需要的依赖。
	ResolveQuery func(ctx context.Context) (query.Deps, error)
}

// DefaultDeps 组装生产依赖：HOME 派生的 go-v1 布局、真实目录锁、proc 适配器与安装解析。
func DefaultDeps() Deps {
	return Deps{
		Resolve:          defaultResolve,
		ResolveLifecycle: defaultResolveLifecycle,
		ResolveKill:      defaultResolveKill,
		ResolveAttach:    defaultResolveAttach,
		ResolveQuery:     defaultResolveQuery,
	}
}

// productionDeps 是已实现 leaf 共用的生产基础依赖。
//
// 分开构造而不是各自重复一遍：`session new`、`session start/stop` 与只读查询必须使用同一个 state
// 布局、同一把锁实现和同一份进程身份端口。
type productionDeps struct {
	paths      storage.Paths
	repository *session.Repository
	locker     *lock.Locker
	adapter    *proc.Adapter
	identity   process.Identity
	// store 是 kill 回执账本；`session new/start/stop` 与只读 `status/list` 都用它区分
	// “已永久删除/正在删除”与“从未存在”。
	store *killstore.Store
	// bindings 是 forward binding 仓库；attach 命令与 service 共用同一实例。
	bindings *workspace.Repository
	// registry 是 epoch/journal 文件入口；attach 命令与 service 共用同一实例。
	registry *workspace.Registry
	// attachments 是 workspace attachment 事务与命令服务：new/kill/lifecycle 共用同一实现。
	attachments *attach.Service
	// discovery 是最近 workspace attachment 的只读解析端口（start/stop/status 省略 positional 时使用）。
	discovery *workspace.Discovery
	// rules 是 Session Rules/Values 的 canonical 持久化入口；kill 的配置批次与 new/start 的物化共用同一
	// 布局实现。
	rules *configstore.Store
	// materializer 是 managed list 物化端口；`session new` 的 bootstrap 与 `session start` 的收敛共用
	// 同一实例。
	materializer *materialize.Materializer
}

// newProductionDeps 读取真实 HOME 并构造基础依赖。
func newProductionDeps(ctx context.Context) (productionDeps, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return productionDeps{}, homeError("User home directory could not be determined")
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		return productionDeps{}, homeError("Session state paths could not be derived from the user home directory")
	}
	locker, err := lock.New(lock.Options{
		Paths: paths,
		// 命令层统一给锁等待设预算与取消源：并发变更命令排队依次完成，SIGINT/SIGTERM 立即取消。
		WaitBudget:  lock.DefaultWaitBudget,
		WaitContext: ctx,
	})
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session lock could not be initialized", nil)
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locker})
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session repository could not be initialized", nil)
	}
	identity := process.New(process.Options{})
	store, err := killstore.NewStore(killstore.Options{
		Paths: paths, Locks: locker, Clock: session.SystemClock{}, Identity: identity,
	})
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Kill receipt store could not be initialized", nil)
	}
	bindings, err := workspace.NewRepository(paths)
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Workspace binding repository could not be initialized", nil)
	}
	registry, err := workspace.NewRegistry(paths)
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Attachment transaction registry could not be initialized", nil)
	}
	discovery, err := workspace.NewDiscovery(workspace.OSIdentity{}, bindings, registry)
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Workspace discovery could not be initialized", nil)
	}
	rulesStore, err := configstore.New(configstore.Options{Paths: paths, Locks: locker})
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session Rules/Values store could not be initialized", nil)
	}
	materializer, err := materialize.New(materialize.Deps{
		Store:  rulesStore,
		Client: control.New,
		Clock:  session.SystemClock{},
	})
	if err != nil {
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session Rules materializer could not be initialized", nil)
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
		return productionDeps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Workspace attachment service could not be initialized", nil)
	}
	return productionDeps{
		paths:        paths,
		repository:   repository,
		locker:       locker,
		adapter:      proc.New(proc.Options{}),
		identity:     identity,
		store:        store,
		bindings:     bindings,
		registry:     registry,
		attachments:  attachments,
		discovery:    discovery,
		rules:        rulesStore,
		materializer: materializer,
	}, nil
}

// defaultResolve 构造 `session new` 的生产依赖。
func defaultResolve(ctx context.Context) (create.Deps, error) {
	base, err := newProductionDeps(ctx)
	if err != nil {
		return create.Deps{}, err
	}
	return create.Deps{
		Paths:      base.paths,
		Repository: base.repository,
		Locks:      base.locker,
		Process:    create.ProcAdapter{Adapter: base.adapter},
		Identity:   base.identity,
		Clock:      session.SystemClock{},
		// 同名未完成 kill 回执必须先收尾，否则新旧 Session 会共用同一个 name 的 audit 事实。
		KillReceipts: base.store,
		Installation: func(ctx context.Context) (install.Installation, error) {
			return install.Resolve(ctx, install.DefaultDeps())
		},
		// 初始 attachment 事务、name 激活与 marker clear 与显式 attach 共用同一服务。
		Attachments: base.attachments,
		// 握手不再写 managed list：初始 revision/HEAD 与 HTTPS 基线由物化器在 candidate preflight
		// 之后完成。显式注入真实实现，避免生产装配拿到 nil。
		Rules: base.materializer,
	}, nil
}

// defaultResolveLifecycle 构造 `session start/stop` 的生产依赖。
func defaultResolveLifecycle(ctx context.Context) (lifecycle.Deps, error) {
	base, err := newProductionDeps(ctx)
	if err != nil {
		return lifecycle.Deps{}, err
	}
	return lifecycle.Deps{
		Paths:      base.paths,
		Repository: base.repository,
		Locks:      base.locker,
		Process:    lifecycle.ProcAdapter{Adapter: base.adapter},
		Identity:   base.identity,
		Clock:      session.SystemClock{},
		Installation: func(ctx context.Context) (install.Installation, error) {
			return install.Resolve(ctx, install.DefaultDeps())
		},
		// 目标解析必须能读 W2X_SESSION；省略 positional 时回退最近的 workspace attachment。
		EnvLookup:  os.LookupEnv,
		Workspaces: base.discovery,
		// start/stop 在 ambient 解析前 reconcile pending journal，并在锁内重试涉及本 UUID 的事务。
		Attachments: base.attachments,
		// UUID 只命中 completed 回执时 start/stop 返回 SESSION_ALREADY_KILLED，不重建 state。
		Receipts: base.store,
		// 显式注入 control 客户端：不要依赖 lifecycle.New 的默认值，生产装配漏注入过去曾直接 panic。
		ControlClient: control.New,
		// start 的 known-pending 收敛与 `--rebuild-rules` 共用同一物化器。
		Rules:  base.materializer,
		Limits: lifecycle.DefaultLimits(),
	}, nil
}

// defaultResolveKill 构造 `session kill` 的生产依赖。
func defaultResolveKill(ctx context.Context) (kill.Deps, error) {
	base, err := newProductionDeps(ctx)
	if err != nil {
		return kill.Deps{}, err
	}
	return kill.Deps{
		Paths:      base.paths,
		Repository: base.repository,
		Locks:      base.locker,
		Store:      base.store,
		Process:    lifecycle.ProcAdapter{Adapter: base.adapter},
		Identity:   base.identity,
		Clock:      session.SystemClock{},
		// 同上：显式注入 control 客户端与 UUID 生成器，避免生产装配漏依赖。
		ControlClient: control.New,
		NewUUID:       session.NewUUIDv4,
		// kill 的 binding 证明、detach-all 批次与 shared guard 都依赖同一个 attachment 服务。
		Attachments: base.attachments,
		// kill 必须能给被 fence 的 Round 写终态账本：注入与 new/start 同一个 config store。
		Rounds: base.rules,
		Limits: kill.DefaultLimits(),
	}, nil
}

// defaultResolveAttach 构造 `session attach/detach` 的生产依赖。
func defaultResolveAttach(ctx context.Context) (attach.Deps, error) {
	base, err := newProductionDeps(ctx)
	if err != nil {
		return attach.Deps{}, err
	}
	return attach.Deps{
		Paths:      base.paths,
		Repository: base.repository,
		Locks:      base.locker,
		Bindings:   base.bindings,
		Registry:   base.registry,
		Identity:   workspace.OSIdentity{},
		Clock:      session.SystemClock{},
	}, nil
}

// defaultResolveQuery 构造只读 `session status/list` 的生产依赖。
//
// 它复用同一份 state 布局、同一把锁实现与同一个 proc 适配器：查询必须看到与 lifecycle 命令完全
// 相同的世界，不能为了“只读”另建一套路径解析或进程身份来源。
func defaultResolveQuery(ctx context.Context) (query.Deps, error) {
	base, err := newProductionDeps(ctx)
	if err != nil {
		return query.Deps{}, err
	}
	provisioned, err := provision.New(provision.Deps{
		Paths:    base.paths,
		Process:  provision.ProcAdapter{Adapter: base.adapter},
		Identity: base.identity,
		Clock:    session.SystemClock{},
		Installation: func(ctx context.Context) (install.Installation, error) {
			return install.Resolve(ctx, install.DefaultDeps())
		},
	})
	if err != nil {
		return query.Deps{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session query dependency is not available", nil)
	}
	return query.Deps{
		Paths:      base.paths,
		Repository: base.repository,
		Provision:  provisioned,
		// 同一个生产适配器既实现候选装配也实现只读所有权证明；查询只使用后者。
		Prover:    provision.ProcAdapter{Adapter: base.adapter},
		EnvLookup: os.LookupEnv,
		// 省略 positional 时用真实 discovery；pending journal 会安全失败而不是猜测目标。
		Workspaces: base.discovery,
		// 只读 attachment 快照复用同一 discovery：只观察 epoch/journal，不 reconcile。
		Attachments: base.discovery,
		// 与 start/stop 共用同一个回执账本：UUID 只命中 completed 回执时查询返回
		// SESSION_ALREADY_KILLED，命中未完成回执返回 SESSION_KILL_IN_PROGRESS，而不是“不存在”。
		Receipts: base.store,
		// stats 用同一个进程身份端口判断观察者是否还活着，用 ps 采样端口读 Whistle 进程树。
		// 两处都显式注入生产实现：零值默认只补在 query 内部副本上，漏装配不会在单测里暴露。
		Identity:  base.identity,
		Processes: &proc.PSSampler{},
		// CPU 窗口与 help 里写明的 1 s 一致；单测通过 Limits 覆盖成更短的窗口。
		Limits: query.DefaultLimits(),
	}, nil
}

// homeError 复用 install 的 WHISTLE_HOME_INVALID 语义。
func homeError(message string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, install.CodeHomeInvalid, message, nil)
}

// newOptions 是 `session new` 的原始 flag 值。
type newOptions struct {
	profiles         []string
	noDefaultProfile bool
	// port 是 --port 原文。
	port string
	// requestCacheSize 是 --req-cache-size 原文。
	requestCacheSize string
	// plugins 是重复的 --plugin 值。
	plugins []string
	// noGlobalPlugins 对应 --no-global-plugins。
	noGlobalPlugins bool
}

// Modules 返回 `session` 命令组已实现的全部 leaf。
//
// 生产入口（`cmd/w2x`）与集成测试共用这一份列表：新增 leaf 时只改这里，测试不会因为手写模块列表
// 漏注册而把真实行为误报成 `CLI_UNKNOWN_COMMAND`。
func Modules(deps Deps) []cli.Module {
	return []cli.Module{
		Module(deps),
		StartModule(deps),
		StopModule(deps),
		AttachModule(deps),
		DetachModule(deps),
		KillModule(deps),
		ListModule(deps),
		StatusModule(deps),
		StatsModule(deps),
	}
}

// identityRetryHelp 说明身份重读不等于 signal 重试，不改变所有权守卫。
const identityRetryHelp = "\n\nProcess identity timeout/io-failed reads are retried up to 3 times with 200 ms backoff, " +
	"within 12.4 s and the current phase deadline. On darwin, identity and ownership topology use in-process sysctl, not external ps/sysctl commands; the second-precision darwin-ps-v1 token remains compatible. " +
	"Other unknown reasons are not retried; exhausted unknown still fails closed. Identity retries do not repeat signals."

// Module 返回 `session new` 命令。
func Module(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "new"},
		Short: "Create a reusable managed Whistle session",
		Descriptor: protocol.Descriptor{
			ID:          "session.new",
			DataVersion: dataVersion,
		},
		Bind: func(cmd *cobra.Command) cli.Handler {
			options := newOptions{}
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().StringVar(&options.port, "port", "",
				"Proxy port; omitted means allocate a free port")
			cmd.Flags().StringVar(&options.requestCacheSize, "req-cache-size", "",
				"Whistle request cache size (default: 3000, range: 600-10000)")
			cmd.Flags().StringArrayVar(&options.plugins, "plugin", nil,
				"Allow a global Whistle plugin (repeatable); cannot be combined with --no-global-plugins")
			cmd.Flags().BoolVar(&options.noGlobalPlugins, "no-global-plugins", false,
				"Disable all global and development plugins")
			cmd.Flags().StringArrayVar(&options.profiles, "profile", nil, "Inject a profile snapshot (repeatable): <name>, project/<name> or global/<name>")
			cmd.Flags().BoolVar(&options.noDefaultProfile, "no-default-profile", false, "Skip automatic project/default and global/default profiles")
			cmd.Long = "Create a managed Whistle instance and register it as a named session.\n\n" +
				"The command only reports success after the instance is verified end to end: process spawned, " +
				"Whistle control API reachable, identity read back, HTTPS capture enabled and the managed rule " +
				"baseline written and read back. A failure rolls the candidate back within a bounded budget; " +
				"if that cleanup cannot be proven complete the session is left in needs-recovery and a later " +
				"`session new` with the same name reports SESSION_NEEDS_RECOVERY instead of starting another instance.\n\n" +
				"Profiles are validated before Whistle starts: explicit profiles in CLI order, then project/default and global/default. " +
				"Use --no-default-profile to skip automatic defaults. Injection is a snapshot; profile edits do not update existing sessions.\n\n" +
				"The managed Whistle keeps running after this command exits. The session name is a reusable alias; " +
				"each session keeps one immutable UUID that later commands address." + identityRetryHelp
			cmd.Example = "  w2x session new ios-login\n" +
				"  w2x session new ios-login --port 8899 --req-cache-size 6000\n" +
				"  w2x session new ios-login --plugin script\n" +
				"  w2x session new android-login --no-global-plugins"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				resolved, err := deps.Resolve(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := create.New(resolved)
				if err != nil {
					return cli.UnaryResult{}, protocol.Wrap(err, protocol.CategoryInternal,
						protocol.CodeInternal, "Session creation is not available", nil)
				}
				result, err := useCase.Run(ctx, create.Input{
					Profiles:                 options.profiles,
					NoDefaultProfile:         options.noDefaultProfile,
					Name:                     args[0],
					Port:                     options.port,
					PortProvided:             cmd.Flags().Changed("port"),
					RequestCacheSize:         options.requestCacheSize,
					RequestCacheSizeProvided: cmd.Flags().Changed("req-cache-size"),
					Plugins:                  options.plugins,
					GlobalPlugins:            !options.noGlobalPlugins,
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data := create.Project(result)
				return cli.UnaryResult{
					Data:     data,
					Text:     create.RenderText(data),
					Warnings: result.Warnings,
					Hints:    data.Session.Hints,
				}, nil
			}}
		},
	}
}

// positionalSession 把 0..1 个位置参数投影成可选 selector。
//
// 空切片表示没有显式目标：此时由目标解析回退到 W2X_SESSION / attachment，最终返回
// SESSION_TARGET_REQUIRED。不做 trim 或大小写折叠。
func positionalSession(args []string) *string {
	if len(args) == 0 {
		return nil
	}
	return &args[0]
}

// diagnosticSelector 把第一个 positional 投影成诊断用的 Session selector。
//
// 诊断的目标解析按“位置 selector → W2X_SESSION → workspace attachment”进行，因此这条信息必须由
// 模块显式提供：框架无法只凭 argv 判断哪个位置参数是 Session，而不是规则名或 URL。
func diagnosticSelector(args []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	return args[0], true
}

// stopOptions 是 `session stop` 的原始输入。它没有命令专属 flag。
type stopOptions struct{}

// StopModule 返回 `session stop` 命令。
func StopModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "stop"},
		Short: "Stop a managed Whistle session without deleting its data",
		Descriptor: protocol.Descriptor{
			ID:          "session.stop",
			DataVersion: dataVersion,
		},
		DiagnosticSelector: diagnosticSelector,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.MaximumNArgs(1)
			cmd.Long = "Stop the Whistle process tree of a managed session and keep its storage.\n\n" +
				"Stop only acts on ownership it can prove: the recorded identity nonce, the Whistle control API, " +
				"the Starting metadata and the process birth marker must all still describe the same incarnation. " +
				"When that proof fails nothing is signalled and the session stays running with " +
				"SESSION_OWNERSHIP_UNPROVEN. A stop that was already started is resumed from its last durable " +
				"checkpoint; if the external cleanup cannot be proven complete the session ends in " +
				"needs-recovery instead of pretending it stopped.\n\n" +
				"The Whistle storage directory, the frozen launch intent and the paths needed to start the session " +
				"again are kept. Use `session kill` for permanent deletion." + identityRetryHelp
			cmd.Example = "  w2x session stop\n" +
				"  w2x session stop ios-login\n" +
				"  w2x session stop 550e8400-e29b-41d4-a716-446655440000"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				resolved, err := deps.ResolveLifecycle(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := lifecycle.New(resolved)
				if err != nil {
					return cli.UnaryResult{}, protocol.Wrap(err, protocol.CategoryInternal,
						protocol.CodeInternal, "Session lifecycle is not available", nil)
				}
				result, err := useCase.Stop(ctx, lifecycle.StopInput{Session: positionalSession(args)})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data := lifecycle.Project(result)
				return cli.UnaryResult{
					Data:     data,
					Text:     lifecycle.RenderText(data),
					Warnings: result.Warnings,
					Hints:    data.Session.Hints,
				}, nil
			}}
		},
	}
}

// startOptions 是 `session start` 的原始 flag 值。
type startOptions struct {
	// port 是 --port 原文；空串表示复用上次端口或自动分配。
	port string
	// rebuildRules 对应 --rebuild-rules。
	rebuildRules bool
}

// StartModule 返回 `session start` 命令。
func StartModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "start"},
		Short: "Start a stopped managed Whistle session on its frozen storage",
		Descriptor: protocol.Descriptor{
			ID:          "session.start",
			DataVersion: dataVersion,
		},
		DiagnosticSelector: diagnosticSelector,
		Bind: func(cmd *cobra.Command) cli.Handler {
			options := startOptions{}
			cmd.Args = cobra.MaximumNArgs(1)
			cmd.Flags().StringVar(&options.port, "port", "",
				"Proxy port; omitted means reuse the last port or allocate a free one")
			cmd.Flags().BoolVar(&options.rebuildRules, "rebuild-rules", false,
				"Rebuild w2x-managed Whistle rules from the local canonical state (stopped sessions only)")
			cmd.Long = "Start a stopped session in place: same immutable storage, regenerated runtime config.\n\n" +
				"The command reuses the `session new` candidate protocol: the candidate plan is persisted before " +
				"anything is spawned, the Whistle identity nonce and API PID are observed again, and a fresh " +
				"preflight must prove HTTPS capture, multiple-choice and the plugin policy. No previous " +
				"observation is reused.\n\n" +
				"After the preflight the w2x-managed rule lists are reconciled from the local canonical state: " +
				"offline Session rule edits are written and read back, an already matching list only advances the " +
				"verified pointer, and any other body, selection or list order reports SESSION_ENV_ARTIFACT_DRIFT " +
				"and rolls the candidate back to stopped. Use --rebuild-rules to authorize overwriting drifted " +
				"artifacts from the local canonical revisions; it never touches Whistle Default, unknown named " +
				"lists or Whistle global Values, and a running session must use `w2x rules rebuild` instead.\n\n" +
				"Without --port the last port is tried first and a free port is allocated only when it is " +
				"unavailable (SESSION_PORT_CHANGED warning); an explicit --port that is in use fails with " +
				"SESSION_PORT_IN_USE and is never replaced. A failed start rolls back within its own budget and " +
				"returns to stopped; it never deletes the Whistle storage. When running, start is an idempotent " +
				"ensure-running: a healthy session returns changed=false and an unhealthy one reports " +
				"SESSION_RUNNING_UNHEALTHY without restarting anything." + identityRetryHelp
			cmd.Example = "  w2x session start\n" +
				"  w2x session start ios-login\n" +
				"  w2x session start ios-login --port 8899\n" +
				"  w2x session start ios-login --rebuild-rules"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				resolved, err := deps.ResolveLifecycle(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := lifecycle.New(resolved)
				if err != nil {
					return cli.UnaryResult{}, protocol.Wrap(err, protocol.CategoryInternal,
						protocol.CodeInternal, "Session lifecycle is not available", nil)
				}
				result, err := useCase.Start(ctx, lifecycle.StartInput{
					Session:      positionalSession(args),
					Port:         options.port,
					PortProvided: cmd.Flags().Changed("port"),
					RebuildRules: options.rebuildRules,
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data := lifecycle.Project(result)
				return cli.UnaryResult{
					Data:     data,
					Text:     lifecycle.RenderText(data),
					Warnings: result.Warnings,
					Hints:    data.Session.Hints,
				}, nil
			}}
		},
	}
}

// killOptions 是 `session kill` 的原始 flag 值。
type killOptions struct {
	// force 只绕过多 workspace 共享保护。
	force bool
}

// KillModule 返回 `session kill` 命令。
//
// 永久删除必须显式给出目标：不接受 ambient attachment，也不接受省略 positional 的形式。
func KillModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "kill"},
		Short: "Permanently delete a managed session and its w2x-owned resources",
		Descriptor: protocol.Descriptor{
			ID:          "session.kill",
			DataVersion: dataVersion,
		},
		DiagnosticSelector: diagnosticSelector,
		Bind: func(cmd *cobra.Command) cli.Handler {
			options := killOptions{}
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().BoolVar(&options.force, "force", false,
				"Delete even when more than one workspace is attached")
			cmd.Long = "Permanently delete a managed session: stop its Whistle process tree and remove the " +
				"Whistle storage, runtime artifacts, operations bookkeeping and the session state itself.\n\n" +
				"The target must be an explicit UUID or current session name; ambient workspace attachment is " +
				"never used as the only evidence. Nothing is signalled or deleted until ownership is proven: a " +
				"running session reuses the `session stop` composite proof, and a session whose recorded process " +
				"is already gone must also prove its old identity nonce is no longer served. When that proof " +
				"fails the session keeps its state and no side effect happens (SESSION_OWNERSHIP_UNPROVEN).\n\n" +
				"Before any destructive step a bounded kill receipt reserves capacity; committing the kill is " +
				"irreversible, so later cleanup runs in fixed batches (process, storage, runtime, operations, " +
				"state) with a checkpoint after each one. If a batch cannot be proven complete within its budget " +
				"the command returns SESSION_KILL_INCOMPLETE with the same retry argv; re-running it continues " +
				"from the pending batch. A UUID that was already deleted returns exit 0, changed=false and " +
				"SESSION_ALREADY_KILLED.\n\n" +
				"The only thing left behind is a non-sensitive kill receipt under the w2x go-v1 receipts " +
				"directory: no identity nonce, generated config, request content or internal path. `--force` only " +
				"bypasses the multiple-workspace guard; it never bypasses ownership or path safety. " +
				"SESSION_KILL_INCOMPLETE at pendingStep process includes this stop's residuals; an empty array does not prove the process is gone." + identityRetryHelp
			cmd.Long += "\n\nIf record stop/abort already committed a compatible terminal ledger, kill preserves its cleanup and cause, repairs Record counters and then clears the pointer. Conflicting terminals still fail closed."
			cmd.Example = "  w2x session kill ios-login\n" +
				"  w2x session kill 550e8400-e29b-41d4-a716-446655440000\n" +
				"  w2x session kill ios-login --force"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				resolved, err := deps.ResolveKill(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := kill.New(resolved)
				if err != nil {
					return cli.UnaryResult{}, protocol.Wrap(err, protocol.CategoryInternal,
						protocol.CodeInternal, "Session kill is not available", nil)
				}
				result, err := useCase.Kill(ctx, kill.Input{Session: args[0], Force: options.force})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data := kill.Project(result)
				return cli.UnaryResult{
					Data:     data,
					Text:     kill.RenderText(data),
					Warnings: result.Warnings,
					Hints:    result.Hints,
				}, nil
			}}
		},
	}
}

// AttachModule 返回 `session attach` 命令。
//
// attach 只改变 workspace → Session 的选择，不启动/停止任何进程，也不做 live probe。
func AttachModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "attach"},
		Short: "Attach the current workspace to a managed session",
		Descriptor: protocol.Descriptor{
			ID:          "session.attach",
			DataVersion: dataVersion,
		},
		DiagnosticSelector: diagnosticSelector,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.ExactArgs(1)
			cmd.Long = "Bind the current workspace (its nearest ancestor binding root) to a managed session.\n\n" +
				"The target must be running or stopped; a transitional lifecycle returns SESSION_BUSY and " +
				"needs-recovery returns SESSION_NEEDS_RECOVERY. Attach never probes Whistle and never starts or " +
				"stops anything: it only records which session this workspace selects.\n\n" +
				"Re-attaching a workspace that already points at the same session is an idempotent success " +
				"(changed=false) and keeps the original attachedAt. Attaching a workspace that is bound elsewhere " +
				"rebinds it in one transaction; the previous session's reverse index is updated in the same batch. " +
				"A binding that lives on an ancestor directory is updated in place (SESSION_ANCESTOR_ATTACHMENT_UPDATED).\n\n" +
				"While `session new` is still finalizing its initial attachment only the original workspace may " +
				"complete it; any other workspace gets SESSION_CREATION_COMMIT_PENDING."
			cmd.Example = "  w2x session attach ios-login\n" +
				"  w2x session attach 550e8400-e29b-41d4-a716-446655440000"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				resolved, err := deps.ResolveAttach(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := attach.NewUseCase(resolved)
				if err != nil {
					return cli.UnaryResult{}, protocol.Wrap(err, protocol.CategoryInternal,
						protocol.CodeInternal, "Workspace attachment is not available", nil)
				}
				outcome, err := useCase.Attach(attach.SelectorInput{Session: args[0]})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data := attach.ProjectAttach(outcome)
				return cli.UnaryResult{
					Data:     data,
					Text:     attach.RenderAttachText(data),
					Warnings: outcome.Warnings,
					Hints:    outcome.Hints,
				}, nil
			}}
		},
	}
}

// DetachModule 返回 `session detach` 命令。
//
// detach 只删除当前目录最近的绑定；它不级联删除 ancestor，也不停止/删除 Session。
func DetachModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "detach"},
		Short: "Remove the current workspace's session attachment",
		Descriptor: protocol.Descriptor{
			ID:          "session.detach",
			DataVersion: dataVersion,
		},
		DiagnosticWorkspaceOnly: true,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.NoArgs
			cmd.Long = "Remove the nearest workspace attachment for the current directory.\n\n" +
				"Detach only forgets which session this workspace selects: the session keeps running and keeps " +
				"its data. Exactly one binding is removed per call; ancestors are never cascaded. When the " +
				"deleted binding was on an ancestor, the result reports the binding root that was removed.\n\n" +
				"If the current directory inherits another (ancestor) binding after the removal, the result " +
				"includes effectiveSessionAfter and a SESSION_PARENT_ATTACHMENT_ACTIVE warning; run the same " +
				"command again to remove that next layer. Having no binding at all is an idempotent success with " +
				"a SESSION_NOT_ATTACHED warning. A binding whose path/hash/schema is unsafe is an operational " +
				"error instead of being treated as missing."
			cmd.Example = "  w2x session detach"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				resolved, err := deps.ResolveAttach(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := attach.NewUseCase(resolved)
				if err != nil {
					return cli.UnaryResult{}, protocol.Wrap(err, protocol.CategoryInternal,
						protocol.CodeInternal, "Workspace attachment is not available", nil)
				}
				outcome, err := useCase.Detach()
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data := attach.ProjectDetach(outcome)
				return cli.UnaryResult{
					Data:     data,
					Text:     attach.RenderDetachText(data),
					Warnings: outcome.Warnings,
					Hints:    outcome.Hints,
				}, nil
			}}
		},
	}
}
