package wait

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/getdata"
)

// ModeTraffic 是 ready.mode 的固定值（COMMANDS §3.1）。
const ModeTraffic = "traffic"

// Options 是一次观察的静态输入。
//
// 过滤式、count 与 timeout 都由命令层校验完毕（usage 错误必须先报）：本层不做参数解析，只接受已经
// 能交给状态机的输入。
type Options struct {
	// Filter 是编译好的过滤表达式；观察必须有过滤式。
	Filter *filter.Filter
	// Count 是需要交付的目标数量（1..observe.MaxCount）。
	Count int
	// Timeout 是从 ready 起计的观察上限。
	Timeout time.Duration
	// PageSize 是发现页大小（1..observe.MaxDiscoveryCount），零值用状态机默认值。
	PageSize int
	// Limits 是状态机节奏与预算，零值用 observe.DefaultLimits()。
	//
	// 生产不覆盖；单测用它把 50 ms/500 ms/5 s 的节奏压到毫秒级。
	Limits observe.Limits
}

// Ready 是 ready 帧需要的字段（COMMANDS §3.1）。
//
// 形状固定：mode、observationId、sessionId、sourceEpoch、readyAt、boundaryKind。身份 nonce、collector
// token 与完整过滤表达式都不在这里——ready 对 Agent 可见，不能携带秘密。
type Ready struct {
	// Mode 固定为 traffic。
	Mode string `json:"mode"`
	// ObservationID 是本次观察的 128 位十六进制标识。
	ObservationID string `json:"observationId"`
	// SessionID 是目标 Session UUID。
	SessionID string `json:"sessionId"`
	// SourceEpoch 是准备时固定的运行 incarnation（不是身份 nonce）。
	SourceEpoch string `json:"sourceEpoch"`
	// ReadyAt 是 ready 产出的时刻（UTC 毫秒）：timeout 从这里起单调计时。
	ReadyAt string `json:"readyAt"`
	// BoundaryKind 是 whistle-end-id 或 empty。
	BoundaryKind observe.BoundaryKind `json:"boundaryKind"`
}

// stateCache 是最近一次成功读取的 state 文件事实。
//
// 观察每轮都要判断 Session 是否还活着，但同一份 state 会被反复读到：先 stat，只有 mtime/size 变了
// 才真正解析，避免每 500 ms 反序列化一次完整 state。
type stateCache struct {
	// modTime 是上次读到 state 时文件的修改时间。
	modTime time.Time
	// size 是上次读到 state 时文件的字节数。
	size int64
	// loaded 表示缓存有效（至少成功读过一次）。
	loaded bool
}

// Observation 是一次已准备好的观察。
//
// 生命周期：`Entry.Prepare` 产出它（固定运行实例、起点、observationId），调用方写出 ready 之后调用
// `Run` 驱动轮询。它不是并发安全的 Plan/Apply 驱动者，但计数快照、观察快照与最近一次 source 可以
// 被其他 goroutine 读取（WP5 每 5 s 写观察者状态文件时不需要停下来）。
// 调用方必须在 Run 返回后或放弃 Run 时调用 Close，释放本观察专用连接。
type Observation struct {
	deps      Deps
	closeOnce sync.Once

	// run 是准备阶段固定的运行实例快照；观察期间不再重新解析目标。
	run source.Run
	// state 是观察状态机（纯逻辑）。
	state *observe.Observation
	// client 是本观察专用的 get-data 端口（短超时档位，端口来自 run）。
	client source.GetData
	// identity 是本观察专用的控制端口身份读取端口。
	identity IdentityProbe
	// identityKey/identityNonce 是准备时固定的身份事实。
	identityKey   string
	identityNonce string
	// serverPID 是准备时从 get-data 信封固定的源实例 PID（契约 §15.7/§15.9）。
	serverPID int
	// observationID 是本次观察的标识（同时是 WP6 状态文件名）。
	observationID string
	// ready 是 ready 帧字段。
	ready Ready

	// readStarted/readEnded 是本次观察的实际读取区间：
	// readStarted 固定为起点探针开始时刻，readEnded 随每轮读取推进。
	readStarted time.Time
	readEnded   time.Time

	// stateCache 是 state 文件的 stat 缓存。
	stateCache stateCache
	// lastIdentityCheck 是上次身份 nonce 核对时刻。
	lastIdentityCheck time.Time
	// transportSince 是本轮传输失败窗口的起点（零值表示当前没有未收敛的传输失败）。
	transportSince time.Time
	// discoveryCount 是本次观察内下一页发现请求要用的 count。
	//
	// 页大小是 get-data 请求形状的一部分：状态机只说“要读一页”，具体多少条由这里按上一页实测的每条
	// 字节数估算。状态必须放在这一层，因为适配器的减半重试只在一次 Do 内有效，跨页就丢了。
	discoveryCount int
	// discoveryMaxCount 是配置页大小，也是估算结果的上界；观察期间不变。
	discoveryMaxCount int

	// mu 保护计数快照、状态机快照与最近一次 source：它们会被观察循环之外的 goroutine 读取。
	mu        sync.Mutex
	counters  Counters
	snapshot  observe.Snapshot
	source    source.Source
	hasSource bool
}

// Prepare 解析目标、完成准入、固定观察起点并建立状态机。
//
// 预算：准入（`source.Admit` 的完整健康探测）与 `count=0` 起点探针共享 10 s 总预算；超了按
// get-data 的 request-timeout 报错（不新造机器可读码），不重试、不隐式 start Session。
//
// 成功后返回的 Observation 已经可以交给等待阶段：调用方写出 ready 后调用 Run。
func (e *Entry) Prepare(ctx context.Context, options Options) (*Observation, error) {
	if options.Filter == nil {
		return nil, internalError("Traffic observation requires a compiled filter", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	budgetCtx, cancel := context.WithTimeout(ctx, e.deps.Limits.PrepareBudget)
	defer cancel()

	run, err := e.deps.Source.Admit(budgetCtx)
	if err != nil {
		return nil, prepareFailure(ctx, budgetCtx, e.deps.Limits.PrepareBudget, err)
	}
	client, err := e.deps.GetData(run.Port)
	if err != nil {
		return nil, source.GetDataFailure(err)
	}
	if client == nil {
		return nil, internalError("Whistle get-data client factory returned nil", nil)
	}
	// 工厂返回的端口归本观察独占；准备失败时尚无 Observation 可交给调用方，必须就地释放。
	transferred := false
	defer func() {
		if !transferred {
			closeIdleConnections(client)
		}
	}()
	identity, err := e.deps.Identity(run.Port)
	if err != nil {
		return nil, internalError("Whistle control identity client could not be initialized", err)
	}
	if identity == nil {
		return nil, internalError("Whistle control identity client factory returned nil", nil)
	}
	defer func() {
		if !transferred {
			closeIdleConnections(identity)
		}
	}()
	identityKey, identityNonce, stateCache, err := e.runIdentityFacts(run)
	if err != nil {
		return nil, err
	}

	// 起点探针同时固定源实例 PID：之后每轮响应都要与它比较，同端口重启后只有 pid 能识别换代
	// （契约 §15.9）。
	started := e.deps.Clock.Now()
	probe, probeErr := client.Do(budgetCtx, getdata.NewEndProbeRequest())
	if probeErr != nil {
		return nil, prepareFailure(ctx, budgetCtx, e.deps.Limits.PrepareBudget, source.GetDataFailure(probeErr))
	}
	ended := e.deps.Clock.Now()
	if !probe.Server.Known() {
		return nil, serverIdentityMissingError()
	}
	boundary := observe.Boundary{Kind: observe.BoundaryEmpty}
	if probe.EndID != nil {
		boundary = observe.Boundary{Kind: observe.BoundaryEndID, EndID: *probe.EndID}
	}
	observationID, idErr := e.deps.NewObservationID()
	if idErr != nil {
		return nil, internalError("Observation id could not be generated", idErr)
	}
	readyAt := e.deps.Clock.Now()
	stateMachine, stateErr := observe.New(observe.Options{
		Context:      ctx,
		Filter:       options.Filter,
		Count:        options.Count,
		Timeout:      options.Timeout,
		ReadyAt:      readyAt,
		Boundary:     boundary,
		ReqCacheSize: run.ReqCacheSize,
		PageSize:     options.PageSize,
		Limits:       options.Limits,
	})
	if stateErr != nil {
		// 参数校验属于命令层（usage 错误必须先报）；到这里仍非法说明装配/校验顺序有 bug。
		return nil, internalError("Traffic observation could not be initialized", stateErr)
	}
	observation := &Observation{
		deps:              e.deps,
		run:               run,
		state:             stateMachine,
		client:            client,
		identity:          identity,
		identityKey:       identityKey,
		identityNonce:     identityNonce,
		serverPID:         probe.Server.PID,
		observationID:     observationID,
		readStarted:       started,
		readEnded:         ended,
		stateCache:        stateCache,
		lastIdentityCheck: readyAt,
		// 发现页从配置页大小开始，之后按上一页响应估算；上界是状态机收敛过的配置值（不另写 100）。
		discoveryCount:    stateMachine.PageSize(),
		discoveryMaxCount: stateMachine.PageSize(),
		ready: Ready{
			Mode:          ModeTraffic,
			ObservationID: observationID,
			SessionID:     run.SessionID,
			SourceEpoch:   run.Incarnation,
			ReadyAt:       session.FormatTimestamp(readyAt),
			BoundaryKind:  boundary.Kind,
		},
	}
	observation.counters.ReadBytes = int64(probe.BodyBytes)
	observation.counters.Polls = 1
	observation.source = source.ObservationSource(run, observationID, observation.readStarted, observation.readEnded)
	observation.hasSource = true
	transferred = true
	return observation, nil
}

// prepareFailure 把准备阶段的失败折算成稳定错误。
//
// 取消优先于预算：`Admit → EnsureHealthy → ProveOwnership` 的 HTTP 探测在 SIGINT/SIGTERM 落地时
// 只会看到一个“控制 API 不可达”之类的失败，把它原样上浮会让 Agent 误以为实例不健康
// （SESSION_RUNNING_UNHEALTHY）。父 ctx 已取消就一律按取消返回，由框架映射成
// CLI_COMMAND_CANCELLED、exit 1（cli-observation-stream.md §7）。
//
// 只有父 ctx 没被取消、准备预算自己到期时，才统一报 request-timeout：此时底层可能是 get-data 的
// cancelled（同一个 ctx 截止），直接上浮会让 Agent 以为是自己取消了命令。
func prepareFailure(parent, budgetCtx context.Context, budget time.Duration, err error) error {
	if errors.Is(parent.Err(), context.Canceled) {
		return protocol.Wrap(parent.Err(), protocol.CategoryOperational, protocol.CodeCancelled,
			"Traffic observation preparation was cancelled", nil)
	}
	if errors.Is(budgetCtx.Err(), context.DeadlineExceeded) {
		return prepareTimeoutError(budget.Milliseconds())
	}
	return err
}

// runIdentityFacts 读取准备时固定的身份 nonce，并顺手建立 state 文件的 stat 缓存。
//
// 身份事实来自 durable running state 的 CurrentRun，并与准入固定的 incarnation 交叉核对：拿 A 代
// 的 nonce 去核对 B 代端口会让“身份不一致”变成随机噪声。
//
// stat 必须在 ReadState **之前**取：这样缓存里的 mtime 不会晚于读到的内容。顺序反了会把“读取期间
// 发生的写入”漏掉——文件已经变成 stopped，而缓存却记着新 mtime，之后每轮都认为文件没变。
func (e *Entry) runIdentityFacts(run source.Run) (key, nonce string, cache stateCache, err error) {
	path, pathErr := e.deps.States.StatePath(run.SessionID)
	if pathErr == nil {
		if info, infoErr := os.Stat(path); infoErr == nil {
			cache = stateCache{modTime: info.ModTime(), size: info.Size(), loaded: true}
		}
	}
	state, readErr := e.deps.States.ReadState(run.SessionID)
	if readErr != nil {
		return "", "", stateCache{}, readErr
	}
	if state == nil {
		receipt, receiptErr := e.deps.Receipts.ReadReceipt(run.SessionID)
		if receiptErr != nil {
			return "", "", stateCache{}, receiptErr
		}
		return "", "", stateCache{}, session.MissingSessionError(run.SessionID, receipt)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		return "", "", stateCache{}, sessionNotRunningError(run.SessionID, state.Lifecycle())
	}
	if running.CurrentRun.IncarnationID != run.Incarnation {
		return "", "", stateCache{}, sessionChangedError(run.SessionID, run.Incarnation, ReasonStateIncarnation)
	}
	if running.CurrentRun.IdentityKey == "" || running.CurrentRun.IdentityNonce == "" {
		// running state 缺身份事实说明 durable 记录不可信：不能拿空 nonce 去比较（那会把任何实例都
		// 判成换代，也不能声称观察到同一个实例）。
		return "", "", stateCache{}, internalError("Running Session has no identity evidence", nil)
	}
	return running.CurrentRun.IdentityKey, running.CurrentRun.IdentityNonce, cache, nil
}

// Ready 返回 ready 帧字段。
func (o *Observation) Ready() Ready { return o.ready }

// ObservationID 返回本次观察的标识。
func (o *Observation) ObservationID() string { return o.observationID }

// SessionID 返回目标 Session UUID。
func (o *Observation) SessionID() string { return o.run.SessionID }

// Counters 返回累计计数快照。
//
// 可并发调用：观察循环在每轮结束时更新，WP5 的观察者状态文件可以独立读取。
func (o *Observation) Counters() Counters {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.counters
}

// Snapshot 返回观察状态机的计数快照（候选/目标/已交付与 pending 摘要）。
//
// 状态机本身不是并发安全的，所以这里返回的是每轮 Apply 之后缓存下来的副本。
func (o *Observation) Snapshot() observe.Snapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	return copySnapshot(o.snapshot)
}

// Source 返回最近一次读取的 source DTO（含 observationId）。
//
// ok 为 false 只可能出现在观察还没有建立起点时；准备成功的观察总有一份。
func (o *Observation) Source() (source.Source, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.hasSource {
		return source.Source{}, false
	}
	return copySource(o.source), true
}

// copySnapshot 复制快照里的切片，避免调用方改动内部缓存。
func copySnapshot(snapshot observe.Snapshot) observe.Snapshot {
	snapshot.PendingTargetIDs = append([]string(nil), snapshot.PendingTargetIDs...)
	snapshot.CoverageReasons = append([]string(nil), snapshot.CoverageReasons...)
	return snapshot
}

// copySource 复制 source DTO 里的 coverage 切片。
func copySource(dto source.Source) source.Source {
	dto.Coverage.ReasonCodes = append([]string(nil), dto.Coverage.ReasonCodes...)
	return dto
}

// currentSource 用固定的观察标识与当前读取区间构造 source DTO。
func (o *Observation) currentSource() source.Source {
	return source.ObservationSource(o.run, o.observationID, o.readStarted, o.readEnded)
}

// Close 释放本观察专用端口的空闲连接；幂等，不影响 Session 或其他观察。
//
// 调用方必须先等 Run 返回，或确认不再调用 Run；本方法不负责中断正在执行的读取。
func (o *Observation) Close() {
	o.closeOnce.Do(func() {
		closeIdleConnections(o.identity)
		closeIdleConnections(o.client)
	})
}

// closeIdleConnections 释放有连接池的端口；纯内存端口没有此生命周期动作。
// 这是 net/http 的可选连接池收尾约定，不关闭共享的 Session 或启动任何业务动作。
func closeIdleConnections(port any) {
	if closer, ok := port.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}
