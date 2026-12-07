// Package wait 是 `traffic wait` 的源层观察入口（检查点 4 / WP4）。
//
// 职责：
//   - 准备：复用 `internal/traffic/source` 的准入（目标解析 + 完整健康探测 + 固定运行实例快照），
//     用一次 `count=0` 探针固定观察起点（空缓存为 “从缓存开头读”），生成 observationId 并产出
//     ready 需要的字段；
//   - 轮询：按 `internal/traffic/observe` 的 Plan 发 get-data 请求、把结果按同样顺序填进 Round、
//     每轮调用 Apply，并把事件交给调用方的回调；
//   - R29 的 Session 故障检测：每轮比对 state 文件（先 stat）、每轮核对响应里的源实例 PID、
//     每 5 s 核对身份 nonce，并把传输故障按有界重试窗口收敛成稳定错误码；
//   - 记录规范化与字段接线复用 search 的路径（`whistlesource.FromRecord` → `capture.Normalize` →
//     `source.Fields`），不另写一份。
//
// 不负责：命令参数解析、ready/summary/end 帧写出、投影与 item 输出（WP5），观察者状态文件的写入
// （WP6，本包只暴露可并发读取的计数快照），以及观察状态机本身的语义（`internal/traffic/observe`）。
//
// 为什么单独一个包：`observe` 已经 import `source`（用它的 Fields 与 Source DTO），把观察入口放进
// `source` 会形成 import 环；接线说明见 docs/traffic-observe.md §1/§7.1。
package wait

import (
	"context"
	"errors"
	"time"

	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/getdata"
)

// 观察入口自己的节奏设置。它们是工程默认（ADR 0019 的工程默认段），不是 Whistle 契约常量；单测用
// Limits 注入更短的节奏，不真等 5 s 或 500 ms。
const (
	// DefaultPrepareBudget 是准备阶段（准入 + 起点探针）的总预算。
	DefaultPrepareBudget = 10 * time.Second
	// DefaultTransportRetryWindow 是传输失败后不向状态机报失败的重试窗口。
	DefaultTransportRetryWindow = 5 * time.Second
	// DefaultTransportRetryInterval 是两次传输重试之间的等待，避免失败时热循环。
	DefaultTransportRetryInterval = 250 * time.Millisecond
	// DefaultIdentityCheckInterval 是身份 nonce 的核对周期。
	DefaultIdentityCheckInterval = 5 * time.Second
)

// Limits 是观察入口的时间预算与探测节奏。
//
// 零值字段在 New 里补成默认值；测试注入更短的窗口即可覆盖分支，不必让用例真的等待秒级时间。
type Limits struct {
	// PrepareBudget 是准备阶段（准入 + 起点探针）的总预算。
	PrepareBudget time.Duration
	// TransportRetryWindow 是传输失败后仍按“可重试”处理的时间窗。
	TransportRetryWindow time.Duration
	// TransportRetryInterval 是两次传输重试之间的等待。
	TransportRetryInterval time.Duration
	// IdentityCheckInterval 是身份 nonce 的核对周期。
	IdentityCheckInterval time.Duration
}

// DefaultLimits 返回生产默认设置。
func DefaultLimits() Limits {
	return Limits{
		PrepareBudget:          DefaultPrepareBudget,
		TransportRetryWindow:   DefaultTransportRetryWindow,
		TransportRetryInterval: DefaultTransportRetryInterval,
		IdentityCheckInterval:  DefaultIdentityCheckInterval,
	}
}

// withDefaults 补齐零值：调用方只关心单项时不必重复默认值。
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.PrepareBudget <= 0 {
		l.PrepareBudget = defaults.PrepareBudget
	}
	if l.TransportRetryWindow <= 0 {
		l.TransportRetryWindow = defaults.TransportRetryWindow
	}
	if l.TransportRetryInterval <= 0 {
		l.TransportRetryInterval = defaults.TransportRetryInterval
	}
	if l.IdentityCheckInterval <= 0 {
		l.IdentityCheckInterval = defaults.IdentityCheckInterval
	}
	return l
}

// StateFiles 是 Session state 文件与 durable state 的只读端口。
//
// 观察循环每轮都要判断 Session 是否还活着，但每次都完整读一遍 state 文件太贵：StatePath 用来先
// stat，只有文件变了才 ReadState。生产实现是 `*session.Repository`。
type StateFiles interface {
	// StatePath 返回该 UUID 的 state 文件绝对路径。
	StatePath(sessionID string) (string, error)
	// ReadState 返回该 UUID 的 durable state；不存在返回 (nil, nil)。
	ReadState(sessionID string) (session.State, error)
}

// Receipts 是 kill 回执查询端口。
//
// 只在 state 文件消失时使用：有已完成回执是 `SESSION_ALREADY_KILLED`，没有回执是
// `SESSION_NOT_FOUND`。生产实现是 `*killstore.Store`。
type Receipts interface {
	// ReadReceipt 返回该 UUID 的回执；没有回执返回 (nil, nil)。
	ReadReceipt(sessionID string) (*session.KillReceipt, error)
}

// Runtime 是运行实例健康端口（与 `source.Runtime` 同一语义，复用 `lifecycle.EnsureHealthy`）。
//
// 只在传输失败超出重试窗口后调用一次：用来区分“Whistle 已经不健康”（报它的稳定错误码）与
// “实例健康但这次读取仍然失败”（报 get-data 的源故障码）。
type Runtime interface {
	// EnsureHealthy 返回 nil 表示实例身份与核心能力可用。
	EnsureHealthy(ctx context.Context, sessionID string) error
}

// IdentityProbe 是一个控制端口上的身份 nonce 读取端口。
//
// 语义与 `internal/session/lifecycle` 的 ProvenGone / stop 证明链一致：返回 value 与 present，
// 失败表示这一次读取没有完成（不是“身份不同”）。
type IdentityProbe interface {
	// IdentityValue 读取一个 Whistle Value；present 为 false 表示该 key 不存在。
	IdentityValue(ctx context.Context, key string) (value string, present bool, err error)
}

// IdentityFactory 为某个控制端口构造身份读取端口（生产实现包 `control.Client`）。
type IdentityFactory func(port int) (IdentityProbe, error)

// Clock 提供可注入的当前时刻。
//
// 观察的时间推进（轮询间隔、5 s 核对、timeout、正文重读窗口）全部靠它，测试用假时钟推进即可。
type Clock interface {
	// Now 返回当前时刻。
	Now() time.Time
}

// WaitFunc 等待 d，或在 ctx 取消时立即返回。
//
// 生产实现用可取消 timer（不用 time.Sleep）；测试实现直接推进假时钟并记录等待，因此轮询节奏可以
// 在毫秒内断言完。
type WaitFunc func(ctx context.Context, d time.Duration) error

// Deps 是观察入口的全部外部依赖。
//
// 必填字段不提供隐式默认实现，避免“默认值只补在内部副本上、生产装配为 nil”的漏装配再次发生。
// 生产装配在 `internal/app/trafficdeps`。
type Deps struct {
	// Source 复用 search/detail 的准入：目标解析、完整健康探测与固定运行实例快照。
	Source *source.Reader
	// States 读取 durable state 与它的文件路径。
	States StateFiles
	// Receipts 在 state 消失时区分 killed 与 not-found。
	Receipts Receipts
	// Runtime 是传输失败窗口之后的一次健康探测。
	Runtime Runtime
	// GetData 为控制端口构造本观察独占的 get-data 端口（生产用短超时档位）。
	// 若端口持有连接池，必须暴露 CloseIdleConnections，由准备失败或 Observation.Close 释放。
	GetData source.ClientFactory
	// Identity 为控制端口构造本观察独占的身份 nonce 读取端口；连接池收尾约定同 GetData。
	Identity IdentityFactory
	// Clock 提供当前时刻；零值使用系统时钟。
	Clock Clock
	// Wait 是可取消的等待；零值使用可取消 timer。
	Wait WaitFunc
	// NewObservationID 生成 128 位十六进制 observationId；零值使用 session.NewUUIDv4。
	NewObservationID func() (string, error)
	// Limits 是准备预算、重试窗口与核对周期。
	Limits Limits
	// CaptureLimits 是记录规范化上限；零值使用 capture.DefaultLimits()。
	//
	// 必须与 search/detail 一致，否则同一条记录在 wait 与 detail 里会得到不同的字节/截断结论。
	CaptureLimits capture.Limits
}

// Entry 是源层观察入口。
//
// 它不含会话级可变状态：每次 Prepare 都重新解析目标、重新准入并固定一个新的运行实例快照，因此
// 同一个 Entry 可以被多次调用复用。
type Entry struct {
	deps Deps
}

// New 校验必填依赖并补齐默认值。
func New(deps Deps) (*Entry, error) {
	if deps.Source == nil {
		return nil, errors.New("traffic wait: traffic source reader is required")
	}
	if deps.States == nil {
		return nil, errors.New("traffic wait: session state reader is required")
	}
	if deps.Receipts == nil {
		return nil, errors.New("traffic wait: kill receipt reader is required")
	}
	if deps.Runtime == nil {
		return nil, errors.New("traffic wait: session runtime probe is required")
	}
	if deps.GetData == nil {
		return nil, errors.New("traffic wait: get-data client factory is required")
	}
	if deps.Identity == nil {
		return nil, errors.New("traffic wait: control identity reader is required")
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	if deps.Wait == nil {
		deps.Wait = timerWait
	}
	if deps.NewObservationID == nil {
		deps.NewObservationID = session.NewUUIDv4
	}
	if deps.CaptureLimits.Metadata.ShortStringBytes <= 0 {
		deps.CaptureLimits = capture.DefaultLimits()
	}
	deps.Limits = deps.Limits.withDefaults()
	return &Entry{deps: deps}, nil
}

// timerWait 是可取消的等待实现。
//
// 不用 time.Sleep：SIGINT/SIGTERM 取消 ctx 时观察循环必须立刻退出，而不是先睡完当前的 500 ms。
func timerWait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isRetryableTransport 判断一个 get-data 失败是否属于“传输层、可在窗口内重试”的类别。
//
// 依据适配器的闭合 reason 集合：端口不再监听（Session 被 stop/kill）、首字节/chunk/总时限超时、
// 连接中途断开都是“这一轮没有读到”，不是“Whistle 说没有新请求”。形状非法、响应过大、HTTP 错误与
// 取消都不是传输失败：它们要么是稳定失败，要么必须立刻结束观察。
func isRetryableTransport(reason getdata.Reason) bool {
	switch reason {
	case getdata.ReasonSourceUnreachable, getdata.ReasonRequestTimeout, getdata.ReasonRequestFailed:
		return true
	default:
		return false
	}
}
