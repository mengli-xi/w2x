// Package trafficdeps 是 `traffic search/detail/replay` 的生产装配根。
//
// 它只做构造与注入，不包含业务逻辑，也不解析 CLI 参数。目标解析、健康探测与 Session state 读取
// 直接复用 `internal/app/configdeps` 的同一条链：rules/values/record 与 traffic 必须对“目标是哪个
// Session”“这个实例是否健康”给出同一个答案，另建一套解析或探测会让两边的结论分叉。
//
// 本包新增两个 Whistle 客户端工厂：get-data 读取当前保留缓存，Composer 发送一次重放；两者都只允许
// loopback 控制地址，且每次调用新建客户端，不复用上一代实例的连接。
package trafficdeps

import (
	"context"
	"os"
	"strconv"

	"w2x/internal/app/configdeps"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/observers"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/source"
	"w2x/internal/traffic/wait"
	"w2x/internal/whistle/composer"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/getdata"
	"w2x/internal/whistle/install"
)

// Default 组装生产依赖：HOME 来自进程环境，`W2X_SESSION` 来自 os.LookupEnv。
//
// ctx 只被转交给共享的 Locker 作为等待取消源；traffic 的只读命令不获取 mutation 锁。
func Default(ctx context.Context) (source.Deps, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return source.Deps{}, protocol.NewError(protocol.CategoryOperational, install.CodeHomeInvalid,
			"User home directory could not be determined", nil)
	}
	return New(ctx, home, os.LookupEnv)
}

// New 在给定的 HOME 与环境变量读取端口上组装依赖。
//
// 参数化 HOME 与 lookup 让测试完全隔离：真实 `~/.w2x`、`~/.WhistleAppData` 与真实进程环境都不参与。
func New(ctx context.Context, home string, envLookup session.EnvLookup) (source.Deps, error) {
	base, err := configdeps.New(ctx, home, envLookup)
	if err != nil {
		return source.Deps{}, err
	}
	return source.Deps{
		// 复用 configdeps 的 AmbientTargets / repository / lifecycle 探测链，不重新构造。
		Targets: base.Targets,
		States:  base.States,
		Runtime: base.Runtime,
		GetData: GetDataClient,
		Clock:   session.SystemClock{},
		Limits:  source.DefaultLimits(),
	}, nil
}

// ObservationDeps 是观察入口（`traffic wait`）的生产装配。
//
// 它与 `New` 共用同一套 go-v1 布局、state 仓库、kill 回执与 lifecycle 探测链：观察期间的 Session
// 故障检测必须与 `session status` 得出同一个结论，另建一套会让两边对“这个 UUID 现在是 stopped 还是
// 被 kill”给出不同答案。
type ObservationDeps struct {
	// Source 是 admission 与 get-data 读取的源层入口。
	Source *source.Reader
	// States 是 state 文件与 durable state 的只读端口（先 stat 再决定重读）。
	States wait.StateFiles
	// Receipts 是 kill 回执查询端口（state 消失时区分 killed 与 not-found）。
	Receipts wait.Receipts
	// Runtime 是传输失败窗口之后的健康探测。
	Runtime wait.Runtime
}

// NewObservationDeps 在给定的 HOME 与环境变量读取端口上组装观察入口依赖。
//
// 不注入任何假实现：生产路径必须自己把仓库、回执、健康探测与 get-data 客户端都接上，避免“默认值只
// 补在内部副本上、生产装配为 nil”的漏装配。
func NewObservationDeps(ctx context.Context, home string, envLookup session.EnvLookup) (ObservationDeps, error) {
	shared, err := configdeps.NewShared(ctx, home)
	if err != nil {
		return ObservationDeps{}, err
	}
	base, err := configdeps.New(ctx, home, envLookup)
	if err != nil {
		return ObservationDeps{}, err
	}
	reader, err := source.New(source.Deps{
		Targets: base.Targets,
		States:  base.States,
		Runtime: base.Runtime,
		GetData: ObservationClient,
		Clock:   session.SystemClock{},
		Limits:  source.DefaultLimits(),
	})
	if err != nil {
		return ObservationDeps{}, err
	}
	return ObservationDeps{
		Source:   reader,
		States:   shared.Repository,
		Receipts: shared.Receipts,
		// 复用 configdeps 的健康探测链：transmission 失败窗口之后的判断与 `session status` 同源。
		Runtime: base.Runtime,
	}, nil
}

// WaitEntry 组装观察入口（`traffic wait` 的源层）。
//
// 命令层只拿它做 Prepare/Run：参数解析、ready 帧与投影仍属于命令层。
func WaitEntry(ctx context.Context) (*wait.Entry, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, protocol.NewError(protocol.CategoryOperational, install.CodeHomeInvalid,
			"User home directory could not be determined", nil)
	}
	return NewWaitEntry(ctx, home, os.LookupEnv)
}

// NewWaitEntry 在给定的 HOME 与环境变量读取端口上组装观察入口。
func NewWaitEntry(ctx context.Context, home string, envLookup session.EnvLookup) (*wait.Entry, error) {
	deps, err := NewObservationDeps(ctx, home, envLookup)
	if err != nil {
		return nil, err
	}
	return wait.New(wait.Deps{
		Source:        deps.Source,
		States:        deps.States,
		Receipts:      deps.Receipts,
		Runtime:       deps.Runtime,
		GetData:       ObservationClient,
		Identity:      IdentityProbe,
		Clock:         session.SystemClock{},
		Limits:        wait.DefaultLimits(),
		CaptureLimits: capture.DefaultLimits(),
	})
}

// ObservationClient 为观察轮询构造 get-data 客户端。
//
// 用 ObservationTimeoutProfile 的短档位（首字节 5s / chunk 空闲 2s / 总时限 10s），不沿用历史查询的
// 30s/15s/120s：观察每 500 ms 一轮，长档位只会把“源已经卡住”的发现时间拖到分钟级。
func ObservationClient(port int) (source.GetData, error) {
	client, err := getdata.New(getdata.Options{
		ControlURL: "http://127.0.0.1:" + strconv.Itoa(port),
		Timeouts:   timeouts(),
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

// timeouts 返回观察轮询的超时档位副本。
func timeouts() *getdata.TimeoutProfile {
	profile := getdata.ObservationTimeoutProfile()
	return &profile
}

// IdentityProbe 为某个控制端口构造身份 nonce 读取端口。
//
// 复用 stop/ProvenGone 的 `control.Client.IdentityValue`：同一个 nonce 判据不能有第二份实现。
func IdentityProbe(port int) (wait.IdentityProbe, error) {
	client, err := control.New(port)
	if err != nil {
		return nil, err
	}
	return controlIdentity{client: client}, nil
}

// controlIdentity 把 control.Client 收窄成观察入口需要的身份读取端口。
//
// 只暴露 IdentityValue 与连接收尾：观察入口不读 control API 的其他字段，也不修改任何 Whistle 状态。
type controlIdentity struct {
	client *control.Client
}

// IdentityValue 见 wait.IdentityProbe。
func (c controlIdentity) IdentityValue(ctx context.Context, key string) (string, bool, error) {
	value, present, failure := c.client.IdentityValue(ctx, key)
	if failure != nil {
		return "", false, failure
	}
	return value, present, nil
}

// CloseIdleConnections 释放本观察专用的 control 连接。
func (c controlIdentity) CloseIdleConnections() { c.client.CloseIdleConnections() }

// RegisterObserver 用进程 HOME 注册一个 `traffic wait` 观察者状态文件。
//
// 布局与 `session stats` 的读取端共用 `configdeps.NewShared`，因此状态文件不会写到一个 stats 看不到
// 的目录。观察者身份（PID birth token）由 observers 包自己采集。
func RegisterObserver(ctx context.Context, sessionID, incarnation, observationID string) (*observers.Writer, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, protocol.NewError(protocol.CategoryOperational, install.CodeHomeInvalid,
			"User home directory could not be determined", nil)
	}
	return NewObserverRegistrar(ctx, home)(sessionID, incarnation, observationID)
}

// NewObserverRegistrar 在给定 HOME 上构造观察者注册函数。
//
// 命令层只拿返回的写入端做 Update/SetPhase/Close；路径派生、写前 Session fence 与原子写都属于
// observers 包。这里参数化 HOME 让生产装配可以被单测在临时目录上调用。
func NewObserverRegistrar(ctx context.Context, home string) func(sessionID, incarnation, observationID string) (*observers.Writer, error) {
	return func(sessionID, incarnation, observationID string) (*observers.Writer, error) {
		shared, err := configdeps.NewShared(ctx, home)
		if err != nil {
			return nil, err
		}
		return observers.Register(observers.Options{
			IdentityContext: ctx,
			Paths:           shared.Paths,
			State:           shared.Repository,
			SessionID:       sessionID,
			Incarnation:     incarnation,
			Command:         observers.CommandTrafficWait,
			ObservationID:   observationID,
		})
	}
}

// Reader 用生产依赖构造源层入口，供命令层解析用例时调用。
func Reader(ctx context.Context) (*source.Reader, error) {
	deps, err := Default(ctx)
	if err != nil {
		return nil, err
	}
	return source.New(deps)
}

// GetDataClient 为某个 Session 的控制端口构造只读 get-data 客户端。
//
// 控制地址只允许 loopback；timeouts 与响应字节上限使用适配器默认值。每次调用新建客户端，不复用
// 其他实例的连接：端口来自本次准入固定的运行快照，跨命令复用可能把请求发到上一代实例。
func GetDataClient(port int) (source.GetData, error) {
	client, err := getdata.New(getdata.Options{
		ControlURL: "http://127.0.0.1:" + strconv.Itoa(port),
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

// Composer 为某个 Session 的控制端口构造 Whistle Composer 客户端。
//
// 控制地址只允许 loopback；composer 客户端不重试，POST 之后的失败由命令层映射成
// REPLAY_EFFECT_UNKNOWN。每次调用新建客户端，不复用其他实例的连接：端口来自本次 replay
// 发送前准入固定的运行快照，跨命令复用可能把请求发到上一代实例。
func Composer(port int) (*composer.Client, error) {
	client, err := composer.New(composer.Options{
		ControlURL: "http://127.0.0.1:" + strconv.Itoa(port),
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}
