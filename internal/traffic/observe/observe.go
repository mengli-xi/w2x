// Package observe 实现检查点 4 `traffic wait` 的观察状态机（纯逻辑）。
//
// 职责：输入是每一轮读到的记录、调用方喂入的读取统计和当前时刻；输出是「下一轮要读什么、交付哪些
// item、发什么 warning、何时结束」。它不做什么：
//   - 不发 HTTP、不读文件、不 sleep、不读真实时钟：时刻一律由调用方通过 Plan/Apply 的 now 参数
//     注入（单调时钟读数即可，本包只做 Sub/Add 与顺序比较）；
//   - 不处理 Session 身份、stop/kill 检测与读取请求的传输（WP4）；
//   - 不做参数解析、投影与输出 envelope（WP5）；
//   - 不保留正文：交付出去的 item 由调用方写走，本包只留 ID、时间与诊断事实。
//
// 接线点（WP4/WP5）见 docs/traffic-observe.md §7：
//
//	for !observation.Done() {
//	    plan := observation.Plan(clock.Now())
//	    time.Sleep(plan.Wait)                        // Wait 已按 timeout 剩余量截断
//	    round := source.Execute(ctx, plan.Requests)  // 发请求，按顺序把结果填回 Round.Results
//	    for _, event := range observation.Apply(round, clock.Now()) {
//	        emit(event)                              // item / warning / summary / failure
//	    }
//	}
//
// Apply 必须每轮调用，即使 plan.Requests 为空：纯时间推进也要判定 timeout 与正文重读窗口。
package observe

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/source"
)

// 观察节奏与预算的默认值。它们是工程默认（DESIGN §5.2/§5.6、ADR 0019 的工程默认段），不是
// Whistle 契约常量；真实负载证明不够时只改这里，单测可以用 Limits 注入更短的节奏。
const (
	// IdlePollInterval 是无进展时的空闲轮询间隔。
	IdlePollInterval = 500 * time.Millisecond
	// CandidateCheckInterval 是候选至少每 5 s 确认一次的间隔（R06）。
	CandidateCheckInterval = 5 * time.Second
	// BodyRetryInterval 是终态响应正文缺失时的重读间隔（R30）。
	BodyRetryInterval = 50 * time.Millisecond
	// BodyRetryWindow 是从首次看到终态算起的正文重读窗口（R30）。
	BodyRetryWindow = 500 * time.Millisecond
	// AnchorReanchorWindow 是 R31 允许重新锚定的「上一轮成功轮询距今」上限。
	AnchorReanchorWindow = 2 * time.Minute
	// CacheAgingThreshold 是 Whistle 老化清理的阈值：只删 endTime 超过 2 分钟的记录（契约
	// §15.5/§15.6，`lib/util/data-server.js:147-200`）。用来判断锚点被删能不能由老化解释。
	//
	// 它是上游事实而不是可调策略，所以不放进 Limits：改这个数字等于改“什么算老化”。
	CacheAgingThreshold = 2 * time.Minute
	// MaxReadBatch 是单次 ids 读取的 ID 上限，与 getdata.MaxRefreshIDs（Whistle 单次 ids 批量）
	// 一致；这里不 import 适配器包，避免纯逻辑依赖 get-data。
	MaxReadBatch = 100
	// MaxDiscoveryCount 是发现页大小上限（Whistle 单页 count 上限）。
	MaxDiscoveryCount = 100
	// MaxTrackedIDs 是候选、目标、已交付与诊断 ID 的合计预算（ADR 0019）。
	MaxTrackedIDs = 4096
	// MaxRecentIDs 是 R31 重新锚定用的「最近见过 ID」列表长度。
	MaxRecentIDs = 64
	// MaxPendingTargetIDs 是 timeout summary 里 pendingTargetIds 的条数上限。
	MaxPendingTargetIDs = 100
	// MaxCount 是 `--count` 上限（COMMANDS §1.3）。
	MaxCount = 500
)

// recentID 是一条“自己见过”的 ID 及其终态事实（R31 重新锚定用）。
//
// 只记重新锚定需要的事实：读到这条记录时它是否已终态（endedAt）、以及有没有记录事实（fact）。
// ID 是 opaque token，只有相等比较（契约 §15.5：序号不补零，字典序不能当连续性证据）。
type recentID struct {
	// id 是 opaque traffic ID。
	id string
	// fact 表示记下这条 ID 时同时读到了记录；false 时无法判断它被删的原因。
	fact bool
	// endedAt 是读到记录时的 endTime；零值表示当时仍在途（fact 为 true 时才有意义）。
	endedAt time.Time
}

// ReasonAnchorEvictedReanchored 是观察侧追加的 coverage reason code（R31）。
//
// 它表达「发现锚点被 Whistle 老化清掉后，用最近见过的 ID 重新锚定过」。Summary.Source 已经带上它；
// 失败路径请用 Snapshot 取同一份 code 追加进 source.coverage.reasonCodes。
const ReasonAnchorEvictedReanchored = "anchor-evicted-reanchored"

// Limits 是观察节奏与容量预算，可整体注入便于单测边界。
//
// 零值字段在 New 里补成 DefaultLimits()，因此生产装配只要不覆盖就是文档里那组默认值。
type Limits struct {
	// MaxTrackedIDs 是候选、目标、已交付与诊断 ID 的合计上限。
	MaxTrackedIDs int
	// MaxReadBatch 是单次 ids 读取的 ID 上限。
	MaxReadBatch int
	// MaxPendingTargetIDs 是 timeout summary 里 pendingTargetIds 的条数上限。
	MaxPendingTargetIDs int
	// MaxRecentIDs 是重新锚定用的近期 ID 列表长度。
	MaxRecentIDs int
	// IdlePollInterval 是空闲轮询间隔。
	IdlePollInterval time.Duration
	// CandidateCheckInterval 是候选核对周期。
	CandidateCheckInterval time.Duration
	// BodyRetryInterval 是正文重读间隔。
	BodyRetryInterval time.Duration
	// BodyRetryWindow 是正文重读窗口。
	BodyRetryWindow time.Duration
	// AnchorReanchorWindow 是允许重新锚定的时间窗。
	AnchorReanchorWindow time.Duration
}

// DefaultLimits 返回生产默认节奏与预算。
func DefaultLimits() Limits {
	return Limits{
		MaxTrackedIDs:          MaxTrackedIDs,
		MaxReadBatch:           MaxReadBatch,
		MaxPendingTargetIDs:    MaxPendingTargetIDs,
		MaxRecentIDs:           MaxRecentIDs,
		IdlePollInterval:       IdlePollInterval,
		CandidateCheckInterval: CandidateCheckInterval,
		BodyRetryInterval:      BodyRetryInterval,
		BodyRetryWindow:        BodyRetryWindow,
		AnchorReanchorWindow:   AnchorReanchorWindow,
	}
}

// withDefaults 补齐零值：调用方只关心单项时不必重复默认值。
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.MaxTrackedIDs <= 0 {
		l.MaxTrackedIDs = defaults.MaxTrackedIDs
	}
	if l.MaxReadBatch <= 0 {
		l.MaxReadBatch = defaults.MaxReadBatch
	}
	if l.MaxPendingTargetIDs <= 0 {
		l.MaxPendingTargetIDs = defaults.MaxPendingTargetIDs
	}
	if l.MaxRecentIDs <= 0 {
		l.MaxRecentIDs = defaults.MaxRecentIDs
	}
	if l.IdlePollInterval <= 0 {
		l.IdlePollInterval = defaults.IdlePollInterval
	}
	if l.CandidateCheckInterval <= 0 {
		l.CandidateCheckInterval = defaults.CandidateCheckInterval
	}
	if l.BodyRetryInterval <= 0 {
		l.BodyRetryInterval = defaults.BodyRetryInterval
	}
	if l.BodyRetryWindow <= 0 {
		l.BodyRetryWindow = defaults.BodyRetryWindow
	}
	if l.AnchorReanchorWindow <= 0 {
		l.AnchorReanchorWindow = defaults.AnchorReanchorWindow
	}
	return l
}

// BoundaryKind 是观察起点的种类（COMMANDS §3.1 的 ready.boundaryKind）。
type BoundaryKind string

const (
	// BoundaryEndID 表示 ready 时 Whistle 缓存已有记录，起点是当时的 endId。
	BoundaryEndID BoundaryKind = "whistle-end-id"
	// BoundaryEmpty 表示 ready 时缓存为空，起点是缓存开头（没有需要跳过的历史记录）。
	BoundaryEmpty BoundaryKind = "empty"
)

// Boundary 是 ready 时固定的起点。
//
// 只有边界之后出现的记录才能成为候选：发现游标从 EndID 开始，发现页里出现的边界记录本身也会被
// 跳过，因此边界之前的记录不会变成候选。
type Boundary struct {
	// Kind 是起点种类。
	Kind BoundaryKind
	// EndID 是 BoundaryEndID 时的缓存尾 ID；BoundaryEmpty 时必须为空。
	EndID string
}

// validate 校验起点的形状。
func (b Boundary) validate() error {
	switch b.Kind {
	case BoundaryEndID:
		if b.EndID == "" {
			return errors.New("traffic observe: whistle-end-id boundary requires a non-empty endId")
		}
		if strings.Contains(b.EndID, ",") {
			// 逗号是上游 ids 参数的分隔符；把它当游标发出去会被拆成两个不存在的游标。
			return errors.New("traffic observe: boundary endId must not contain a comma")
		}
	case BoundaryEmpty:
		if b.EndID != "" {
			return errors.New("traffic observe: empty boundary must not carry an endId")
		}
	default:
		return fmt.Errorf("traffic observe: unknown boundary kind %q", b.Kind)
	}
	return nil
}

// Options 是一次观察的静态输入。
//
// 必填事实都不提供隐式默认：本包宁可报内部错误，也不让装配漏洞在第一个请求之后才暴露。
type Options struct {
	// Context 传给过滤求值（取消与过滤预算）。零值用 context.Background()。
	Context context.Context
	// Filter 是编译好的过滤表达式；观察必须有过滤式。
	Filter *filter.Filter
	// Count 是需要交付的目标数量（1..MaxCount）。
	Count int
	// Timeout 是从 ReadyAt 起的观察上限。
	Timeout time.Duration
	// ReadyAt 是 ready 帧产出的时刻：timeout 从这里起单调计时。
	ReadyAt time.Time
	// Boundary 是 ready 时固定的起点。
	Boundary Boundary
	// ReqCacheSize 是本次运行冻结的 Whistle 请求缓存清理阈值（R31 的 2× 判断用）。
	ReqCacheSize int
	// PageSize 是发现页大小（1..MaxDiscoveryCount），零值用 MaxDiscoveryCount。
	PageSize int
	// Limits 是节奏与预算，零值用 DefaultLimits()。
	Limits Limits
}

// Observation 是一次观察的全部可变状态。
//
// 不是并发安全的：一个观察者只在一条轮询循环里被 Plan/Apply 调用。
type Observation struct {
	ctx          context.Context
	filter       *filter.Filter
	count        int
	timeout      time.Duration
	readyAt      time.Time
	boundary     Boundary
	pageSize     int
	reqCacheSize int
	limits       Limits

	// 发现状态
	cursor           string
	checkAnchor      bool
	pushdownURLValue string
	discoveryBacklog bool
	lastDiscoveryAt  time.Time
	recentIDs        []recentID
	failedAnchorIDs  map[string]bool
	// anchorProbeIDs 非空表示正在等待一次锚点存在性核对（R31）。有它时 Plan 只发这次核对：游标还是
	// 那个已缺失的锚点，发发现请求只会拿到上游的静默回退页。
	anchorProbeIDs  []string
	coverageReasons []string
	requiresTunnel  bool
	hostConditions  []string

	// 观察状态
	entries       map[string]*entry
	diagnostics   map[string]filter.Evaluation
	tunnelWarned  map[string]bool
	selected      int
	delivered     int
	lastRefreshAt time.Time
	// candidateRotation 是候选核对批次的轮转起点：候选集合变化时，下一轮从上次结束的位置开始，
	// 避免长期总是先核对同一批 ID。
	candidateRotation int

	// 统计与 summary 聚合
	stats           Stats
	summaryReasons  map[capture.Reason]bool
	summaryComplete bool
	source          source.Source
	hasSource       bool

	// 结束状态
	finished bool
	failure  *protocol.Error
}

// New 校验输入并建立观察状态机。
//
// 它不读时钟、不发请求：起点与 ready 时刻都由调用方给出（WP4 在 ready 帧之前完成身份与 endId
// 探测）。任何必填事实缺失都返回内部错误，让装配问题在第一个请求之前暴露。
func New(options Options) (*Observation, error) {
	if options.Filter == nil {
		return nil, errors.New("traffic observe: compiled filter is required")
	}
	if options.Count < 1 || options.Count > MaxCount {
		return nil, fmt.Errorf("traffic observe: count must be 1..%d", MaxCount)
	}
	if options.Timeout <= 0 {
		return nil, errors.New("traffic observe: timeout must be positive")
	}
	if options.ReadyAt.IsZero() {
		return nil, errors.New("traffic observe: ready time is required")
	}
	if options.ReqCacheSize <= 0 {
		return nil, errors.New("traffic observe: request cache size is required")
	}
	if err := options.Boundary.validate(); err != nil {
		return nil, err
	}
	pageSize := options.PageSize
	if pageSize <= 0 {
		pageSize = MaxDiscoveryCount
	}
	if pageSize > MaxDiscoveryCount {
		pageSize = MaxDiscoveryCount
	}
	ctx := options.Context
	if ctx == nil {
		ctx = context.Background()
	}
	pushdown := options.Filter.Pushdown()
	observation := &Observation{
		ctx:              ctx,
		filter:           options.Filter,
		count:            options.Count,
		timeout:          options.Timeout,
		readyAt:          options.ReadyAt,
		boundary:         options.Boundary,
		pageSize:         pageSize,
		reqCacheSize:     options.ReqCacheSize,
		limits:           options.Limits.withDefaults(),
		cursor:           options.Boundary.EndID,
		checkAnchor:      options.Boundary.Kind == BoundaryEndID,
		discoveryBacklog: true,
		lastDiscoveryAt:  options.ReadyAt,
		failedAnchorIDs:  map[string]bool{},
		requiresTunnel:   options.Filter.RequiresTunnel(),
		hostConditions:   options.Filter.HostConditions(),
		entries:          map[string]*entry{},
		diagnostics:      map[string]filter.Evaluation{},
		tunnelWarned:     map[string]bool{},
		summaryReasons:   map[capture.Reason]bool{},
		summaryComplete:  true,
	}
	if pushdown.Applied {
		observation.pushdownURLValue = pushdown.URL
	}
	// 起点 endId 也是“我们自己见过的 ID”：R31 重新锚定时它可能是最近仍可用的锚点。它没有记录
	// 事实（准备阶段只读了缓存尾 ID），因此不能用来判断老化。
	observation.noteSeen(options.Boundary.EndID, false, time.Time{})
	return observation, nil
}

// Done 报告观察是否已结束（Apply 已经返回 summary 或 failure）。
func (o *Observation) Done() bool { return o.finished }

// PageSize 返回状态机使用的配置页大小上限（New 已按 MaxDiscoveryCount 收敛）。
//
// 观察入口按它作为发现页 count 估算的上界：状态机只描述“要读一页”，具体页大小由调用方按上一页响应
// 决定，但不得越过这个配置值。
func (o *Observation) PageSize() int { return o.pageSize }

// deadline 返回本次观察的 timeout 截止时刻（从 ready 起单调计时）。
func (o *Observation) deadline() time.Time { return o.readyAt.Add(o.timeout) }

// ReadKind 是本轮读取的语义类别。
//
// Verify/Full/BodyRetry 都是「按 ID 完整读取」，形状相同；分开是为了让调用方按语义决定请求形状
// （例如给正文重读更高优先级）和统计，本包只按语义解释结果。
type ReadKind string

const (
	// ReadDiscovery 从发现游标向后翻一页，并核对锚点存在性。
	ReadDiscovery ReadKind = "discovery"
	// ReadRefresh 轻量核对一批 ID 是否仍在缓存、是否已出现 endTime（目标、已交付、候选）。
	ReadRefresh ReadKind = "refresh"
	// ReadVerify 完整读取一条已到终态的候选并重新求值（候选核对）。
	ReadVerify ReadKind = "verify"
	// ReadFull 完整读取一条已到终态的目标（交付前必须做）。
	ReadFull ReadKind = "full"
	// ReadBodyRetry 是正文重读：仍按 ID 完整读取，但受 R30 的 50ms/500ms 窗口约束。
	ReadBodyRetry ReadKind = "body-retry"
	// ReadAnchorProbe 是一次锚点存在性核对：用轻量 ids 刷新回答“最近见过的 ID 里哪些仍在缓存”
	// （R31）。请求形状与 ReadRefresh 相同（`status=-0`），语义不同：结果不参与候选/目标的存活
	// 判定，只用来决定重新锚定到哪一条，或是否需要报边界失效。
	ReadAnchorProbe ReadKind = "anchor-probe"
)

// Read 是本包要求调用方执行的一次读取。
//
// 它刻意不依赖 `getdata.Request`：适配器的请求组合与短超时在并行演进，本包只描述语义
// （读什么、多少、要不要核对锚点），由 WP4 翻译成具体的 get-data 请求。
type Read struct {
	// Kind 是读取语义。
	Kind ReadKind
	// Cursor 是发现游标；空串表示从缓存开头读（WP4 映射成 Whistle 的初始 sentinel）。
	Cursor string
	// Count 是发现页大小。
	Count int
	// URL 是下推给 Whistle 的 URL 必要条件；空串表示不下推。
	URL string
	// CheckAnchor 要求在同一次发现读取里核对 Cursor 是否仍在缓存（composerTime 存在性）。
	CheckAnchor bool
	// IDs 是 Refresh/Verify/Full/BodyRetry 要读的 traffic ID（顺序即期望的结果顺序）。
	IDs []string
}

// RecordResult 是一条完整读到的记录。
type RecordResult struct {
	// Capture 是规范化后的记录。
	Capture capture.Capture
	// Sse 是 Whistle 的 isSse 事实（契约 §15.10）：SSE 正文只在 frames 里，不做正文重读。
	Sse bool
	// BodyDiscarded 是 Whistle 把响应正文整段丢弃的事实（记录里 `res.body: false`，契约 §4）：
	// 正文不会再出现，不做正文重读。
	BodyDiscarded bool
}

// Liveness 是一条 ID 的轻量存活核对结果。
//
// Present=false 表示该 ID 已不在当前保留缓存里；Ended 表示记录已出现 endTime（终态提示）。
// 轻量核对不提供过滤字段，因此候选的重新求值必须走 Verify/Full 的完整读取。
type Liveness struct {
	// ID 是被核对的 traffic ID。
	ID string
	// Present 表示该 ID 仍在缓存里。
	Present bool
	// Ended 表示该记录已出现 endTime。
	Ended bool
}

// ReadResult 是对一次 Read 的结果。
type ReadResult struct {
	// Request 原样带回被回答的 Read：本包据此知道问了哪些 ID、是否需要看锚点。
	Request Read
	// Records 是读到的记录，按 trafficId 索引；ID 读取里缺失的 ID 不在其中。
	Records map[string]RecordResult
	// Liveness 是 ReadRefresh 的逐 ID 存活核对结果。
	Liveness []Liveness
	// NewIDs 是发现响应的 newIds（Whistle 观察顺序，旧→新）。
	NewIDs []string
	// PageSize 是这一次发现请求实际使用的页大小（适配器可能因响应过大减半过）。
	//
	// 它可能小于 Request.Count（调用方按上一页估算调小过），“本页是否满页”必须按它判断；0 表示调用方
	// 没有提供，这时才退回 Request.Count。
	PageSize int
	// LastID 是发现页最后一条命中记录；空表示没有可推进的锚点。
	LastID string
	// AnchorPresent 只在 Request.CheckAnchor 时有意义：锚点是否仍在缓存。
	AnchorPresent bool
	// AnchorTime 是锚点仍在缓存时锚点自身的时间事实（R31 的老化判定用）；nil 表示本轮没有可用事实，
	// 不能据此改写已经记下的终态事实。
	AnchorTime *AnchorTime
}

// AnchorTime 是锚点核对里锚点自身的时间事实。
//
// 上游的 `data.composerTime` 带 startTime/endTime（契约 §15.1、§15.5）：EndedAt 非 nil 说明锚点
// 已经终态；nil 说明仍在途。观察层用它刷新“最新见过记录”的终态事实。
type AnchorTime struct {
	// EndedAt 是锚点的 endTime；nil 表示锚点仍在途。
	EndedAt *time.Time
}

// RoundStats 是调用方喂入的一轮计数增量。
//
// 这些值由调用方测（轮询次数、读取字节、是否下推），本包只累加后放进 summary.stats。
type RoundStats struct {
	// Polls 是本轮实际发出的 get-data 请求数。
	Polls int
	// ReadBytes 是本轮读到的响应字节数。
	ReadBytes int64
	// PushedDown 表示本轮读取向下推了 URL 条件。
	PushedDown bool
}

// Round 是一轮读取的全部输入。
type Round struct {
	// Results 与 Plan.Requests 一一对应。
	Results []ReadResult
	// Source 是本轮读取的 source DTO；本包只保留最新一份并原样放进 summary。
	Source source.Source
	// Stats 是本轮计数增量。
	Stats RoundStats
	// Err 是本轮读取失败（源不可达、Session 换代等）。非 nil 时本包结束观察，不再处理 Results。
	Err error
}

// Plan 是本轮要执行的动作。
type Plan struct {
	// Requests 是按顺序要发出的读取；每个结果都要按同样顺序填回 Round.Results。
	Requests []Read
	// Wait 是发出 Requests 之前应等待的时间：状态机已按空闲间隔、候选核对周期、正文重读时刻与
	// timeout 剩余量算好，调用方不再自己决定轮询节奏。Requests 非空时 Wait 恒为 0。
	Wait time.Duration
	// Done 表示观察已结束，调用方应停止轮询。
	Done bool
}

// Plan 计算本轮要发出的读取与等待时间。
//
// 它只读状态、不改状态：同样的 now 会得到同样的 Plan（便于 WP4 重试与单测）。到期动作按
// 「发现 → 存活核对 → 完整读取/正文重读」排列；正文重读与终态完整读取总是立即执行（Wait=0），
// 空闲间隔只作用于没有待办动作的时候。R31 的锚点核对待处理时只发这一次核对（游标还是已缺失的
// 锚点，发发现请求只会拿到上游的静默回退页）。
func (o *Observation) Plan(now time.Time) Plan {
	if o.finished {
		return Plan{Done: true}
	}
	if len(o.anchorProbeIDs) > 0 {
		// R31 的锚点核对先于一切：游标还是那个已缺失的锚点，这时发发现请求只会拿到上游的静默回退
		// 页；核对结果决定重新锚定到哪一条，或是否需要报边界失效。
		return Plan{Requests: []Read{{Kind: ReadAnchorProbe, IDs: append([]string(nil), o.anchorProbeIDs...)}}}
	}

	// 下一个必须动作的时刻。timeout 截止本身也是一次必须动作（Apply 收尾），因此它是 Wait 的
	// 最迟上限：调用方不会睡过 deadline。
	next := o.deadline()

	discoveryAt := time.Time{}
	if o.needsDiscovery() {
		discoveryAt = o.lastDiscoveryAt.Add(o.limits.IdlePollInterval)
		if o.discoveryBacklog {
			// 满页立即续读：有 backlog 时不空闲等待。
			discoveryAt = now
		}
		if discoveryAt.Before(next) {
			next = discoveryAt
		}
	}

	refreshAt := time.Time{}
	if o.hasRefreshables() {
		if o.lastRefreshAt.IsZero() {
			refreshAt = now
		} else {
			refreshAt = o.lastRefreshAt.Add(o.limits.IdlePollInterval)
		}
		if refreshAt.Before(next) {
			next = refreshAt
		}
	}

	if candidateAt, ok := o.earliestCandidateCheck(); ok && candidateAt.Before(next) {
		next = candidateAt
	}

	// 正文重读时刻（含窗口截止）也要参与下一次唤醒：未到期的 bodyRetryAt 如果不算进来，调用方会
	// 按空闲间隔睡过去，50 ms 的重读退化成每 500 ms 一次，正文晚到的 item 会被推迟一个空闲周期。
	if bodyAt, ok := o.earliestBodyWakeup(); ok && bodyAt.Before(next) {
		next = bodyAt
	}

	if len(o.dueReads(now)) > 0 {
		next = now
	}

	wait := next.Sub(now)
	if wait < 0 {
		wait = 0
	}
	if wait > 0 {
		return Plan{Wait: wait}
	}

	plan := Plan{}
	if o.needsDiscovery() && !discoveryAt.After(now) {
		plan.Requests = append(plan.Requests, Read{
			Kind:        ReadDiscovery,
			Cursor:      o.cursor,
			Count:       o.pageSize,
			URL:         o.pushdownURLValue,
			CheckAnchor: o.checkAnchor,
		})
	}
	var refreshIDs []string
	if o.hasRefreshables() && !refreshAt.After(now) {
		refreshIDs = append(refreshIDs, o.refreshIDs()...)
	}
	refreshIDs = append(refreshIDs, o.dueCandidateIDs(now)...)
	for _, batch := range chunkIDs(refreshIDs, o.limits.MaxReadBatch) {
		plan.Requests = append(plan.Requests, Read{Kind: ReadRefresh, IDs: batch})
	}
	for _, due := range o.dueReads(now) {
		plan.Requests = append(plan.Requests, Read{Kind: due.kind, IDs: []string{due.id}})
	}
	plan.Requests = mergeReads(plan.Requests, o.limits.MaxReadBatch)
	return plan
}

// earliestBodyWakeup 返回正文重读窗口内最早需要唤醒的时刻。
//
// 两类时刻都要算：
//   - 未到期的 bodyRetryAt：R30 的 50 ms 重读节奏本身；
//   - 正文窗口截止（terminalSeenAt + BodyRetryWindow）：即使重读间隔比窗口还长，也不能睡过窗口
//     右端，否则“超窗照常交付”会被再推迟一个空闲周期。
//
// 没有待重读的条目时 ok=false。Plan 只读状态，这里也不改状态。
func (o *Observation) earliestBodyWakeup() (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, item := range o.entries {
		if item.bodyRetryAt.IsZero() {
			continue
		}
		for _, at := range []time.Time{item.bodyRetryAt, o.bodyWindowEnd(item)} {
			if at.IsZero() {
				continue
			}
			if !found || at.Before(earliest) {
				earliest = at
				found = true
			}
		}
	}
	return earliest, found
}

// bodyWindowEnd 返回一条条目的正文窗口截止时刻（未见过终态时为零值）。
func (o *Observation) bodyWindowEnd(item *entry) time.Time {
	if item.terminalSeenAt.IsZero() {
		return time.Time{}
	}
	return item.terminalSeenAt.Add(o.limits.BodyRetryWindow)
}

// needsDiscovery 报告是否还需要发现新记录（目标槽位未满）。
//
// 槽满后停止发现（DESIGN §5.2）：已锁定的目标不再依赖无关尾游标的存活，锚点丢失也不再是错误。
func (o *Observation) needsDiscovery() bool { return o.selected < o.count }

// hasRefreshables 报告是否存在需要每轮核对的锁定目标或已交付目标。
func (o *Observation) hasRefreshables() bool {
	for _, item := range o.entries {
		if item.role == roleTarget || item.role == roleDelivered {
			return true
		}
	}
	return false
}

// earliestCandidateCheck 返回最早的候选核对时刻。
func (o *Observation) earliestCandidateCheck() (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, item := range o.entries {
		if item.role != roleCandidate || item.nextCheckAt.IsZero() {
			continue
		}
		if !found || item.nextCheckAt.Before(earliest) {
			earliest = item.nextCheckAt
			found = true
		}
	}
	return earliest, found
}

// refreshIDs 返回本轮要轻量核对的锁定/已交付目标，按锁定顺序稳定排列。
func (o *Observation) refreshIDs() []string {
	targets := make([]*entry, 0, len(o.entries))
	for _, item := range o.entries {
		if item.role == roleTarget || item.role == roleDelivered {
			targets = append(targets, item)
		}
	}
	sortEntries(targets)
	ids := make([]string, 0, len(targets))
	for _, item := range targets {
		ids = append(ids, item.id)
	}
	return ids
}

// dueCandidateIDs 返回到期需要核对的候选，按 (nextCheckAt, id) 稳定排列。
func (o *Observation) dueCandidateIDs(now time.Time) []string {
	candidates := make([]*entry, 0, len(o.entries))
	for _, item := range o.entries {
		if item.role == roleCandidate && !item.nextCheckAt.IsZero() && !item.nextCheckAt.After(now) {
			candidates = append(candidates, item)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].nextCheckAt.Equal(candidates[j].nextCheckAt) {
			return candidates[i].nextCheckAt.Before(candidates[j].nextCheckAt)
		}
		return candidates[i].id < candidates[j].id
	})
	ids := make([]string, 0, len(candidates))
	for _, item := range candidates {
		ids = append(ids, item.id)
	}
	if len(ids) > 1 {
		if offset := o.candidateRotation % len(ids); offset > 0 {
			// 轮转只在跟踪集合发生变化或调用方只执行了部分批次时可见；全量执行时每个候选仍然每 5 s
			// 至少被核对一次（本包把全部到期 ID 分批发出）。
			ids = append(append([]string(nil), ids[offset:]...), ids[:offset]...)
		}
	}
	return ids
}

// dueRead 是一条到期的完整读取。
type dueRead struct {
	kind ReadKind
	id   string
}

// dueReads 返回到期需要立刻执行的完整读取（正文重读排在首次完整读取之前）。
func (o *Observation) dueReads(now time.Time) []dueRead {
	entries := make([]*entry, 0, len(o.entries))
	for _, item := range o.entries {
		entries = append(entries, item)
	}
	sortEntries(entries)
	body := make([]dueRead, 0, len(entries))
	first := make([]dueRead, 0, len(entries))
	for _, item := range entries {
		switch item.role {
		case roleTarget, roleCandidate:
		default:
			continue
		}
		if !item.bodyRetryAt.IsZero() {
			if !item.bodyRetryAt.After(now) {
				body = append(body, dueRead{kind: ReadBodyRetry, id: item.id})
			}
			continue
		}
		if !item.readDue {
			continue
		}
		kind := ReadFull
		if item.role == roleCandidate {
			kind = ReadVerify
		}
		first = append(first, dueRead{kind: kind, id: item.id})
	}
	return append(body, first...)
}

// mergeReads 把相邻的同类别单 ID 读取合并成一批（不超过 maxBatch），减少请求数并保持顺序。
func mergeReads(reads []Read, maxBatch int) []Read {
	if maxBatch <= 0 {
		maxBatch = MaxReadBatch
	}
	merged := make([]Read, 0, len(reads))
	for _, read := range reads {
		if read.Kind == ReadDiscovery || read.Kind == ReadRefresh {
			merged = append(merged, read)
			continue
		}
		last := len(merged) - 1
		if last >= 0 && merged[last].Kind == read.Kind && len(merged[last].IDs) < maxBatch {
			merged[last].IDs = append(merged[last].IDs, read.IDs...)
			continue
		}
		merged = append(merged, read)
	}
	return merged
}

// chunkIDs 把 ID 列表切成不超过 size 的批次。
func chunkIDs(ids []string, size int) [][]string {
	if len(ids) == 0 {
		return nil
	}
	if size <= 0 {
		size = MaxReadBatch
	}
	batches := make([][]string, 0, (len(ids)+size-1)/size)
	for start := 0; start < len(ids); start += size {
		end := start + size
		if end > len(ids) {
			end = len(ids)
		}
		batches = append(batches, ids[start:end])
	}
	return batches
}

// sortEntries 按锁定顺序（selectionIndex）与发现时刻稳定排列条目。
//
// 候选没有锁定顺序，用首次发现时刻与 ID 兜底：Plan 的批次顺序必须只由状态决定，不能受 map
// 迭代顺序影响，否则同样的状态会发出不同的请求批次。
func sortEntries(entries []*entry) {
	sort.Slice(entries, func(i, j int) bool {
		left, right := entries[i], entries[j]
		if left.selectionIndex != right.selectionIndex {
			return left.selectionIndex < right.selectionIndex
		}
		if !left.firstSeenAt.Equal(right.firstSeenAt) {
			return left.firstSeenAt.Before(right.firstSeenAt)
		}
		return left.id < right.id
	})
}
