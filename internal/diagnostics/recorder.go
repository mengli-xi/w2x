package diagnostics

import (
	"errors"
	"os"
	"time"

	"w2x/internal/buildinfo"
	"w2x/internal/cli"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// globalCommands 是不写诊断的命令。
//
// `session new` 在自己的 state 发布之前没有可判定的目标，`session list` 不是针对某一个 Session 的
// 命令；两者都不产生诊断行，避免出现“一条几乎总是解析失败”或“一条枚举命令给
// 每个 Session 都写一行”的日志噪声。
var globalCommands = map[string]struct{}{
	"session.new":  {},
	"session.list": {},
}

// AfterAppendInfo 是诊断写入完成后交给可选只读旁路钩子的上下文。
//
// 它只复用本次已经读到的 state 与结束时间，不暴露 argv、输出或任何业务正文。
type AfterAppendInfo struct {
	// FinishedAt 是诊断事件使用的命令结束时刻。
	FinishedAt time.Time
	// State 是命令结束时读到的最新 Session state（只读）。
	State session.State
}

// Deps 是 Recorder 的依赖注入点。
type Deps struct {
	// Repository 必填：只读解析 Session state 与 name 索引。
	Repository *session.Repository
	// Workspaces 是最近 workspace attachment 的只读解析端口；必填，生产实现是 workspace.Discovery。
	//
	// 它只读当前绑定，不 reconcile pending journal：诊断不能为了拿到日志目标而修复业务状态。
	Workspaces session.WorkspaceAttachments
	// Sink 是终态事件追加端口；必填。
	Sink Sink
	// Clock 提供事件时间；默认 session.SystemClock{}。
	Clock session.Clock
	// Version 是写入事件的版本号；默认 buildinfo.Version（不含 personal 后缀）。
	Version string
	// Flavor 是写入事件的 flavor；默认 buildinfo.Flavor。
	Flavor string
	// SelfMetrics 采样本进程资源；默认调用 process.SelfUsage（getrusage）。
	SelfMetrics func() SelfMetrics
	// AfterAppend 是诊断事件追加完成后的可选旁路钩子（distribution 为 nil）。
	//
	// 它在命令输出写完、durationMs 固定并写完诊断事件之后调用，因此不会影响命令输出、退出码或
	// durationMs；任何 panic 或失败都会被吞掉。
	AfterAppend func(AfterAppendInfo)
}

// Recorder 是 cli.CommandDiagnostics 的实现：命令前只读解析目标 Session，命令后追加一条终态。
//
// 它不持有跨命令状态：一次进程只执行一条命令，目标 Session 与开始时间都封在 Begin 返回的闭包里。
type Recorder struct {
	repository  *session.Repository
	workspaces  session.WorkspaceAttachments
	sink        Sink
	clock       session.Clock
	version     string
	flavor      string
	selfMetrics func() SelfMetrics
	afterAppend func(AfterAppendInfo)
}

// NewRecorder 校验依赖并构造 Recorder。
func NewRecorder(deps Deps) (*Recorder, error) {
	if deps.Repository == nil {
		return nil, errors.New("diagnostics: repository is required")
	}
	if deps.Workspaces == nil {
		return nil, errors.New("diagnostics: workspace attachments are required")
	}
	if deps.Sink == nil {
		return nil, errors.New("diagnostics: sink is required")
	}
	clock := deps.Clock
	if clock == nil {
		clock = session.SystemClock{}
	}
	version := deps.Version
	if version == "" {
		version = buildinfo.Version
	}
	flavor := deps.Flavor
	if flavor == "" {
		flavor = string(buildinfo.Flavor)
	}
	selfMetrics := deps.SelfMetrics
	if selfMetrics == nil {
		selfMetrics = readSelfMetrics
	}
	return &Recorder{
		repository:  deps.Repository,
		workspaces:  deps.Workspaces,
		sink:        deps.Sink,
		clock:       clock,
		version:     version,
		flavor:      flavor,
		selfMetrics: selfMetrics,
		afterAppend: deps.AfterAppend,
	}, nil
}

// Begin 见 cli.CommandDiagnostics。
//
// 解析顺序与业务目标一致：位置 selector → `W2X_SESSION` → 最近 workspace attachment（
// `session detach` 这类“目标固定是当前绑定”的命令跳过前两步）。解析失败、目标不存在、状态不可信
// 都返回 nil：诊断不是业务错误通道，也不做任何修复。
func (r *Recorder) Begin(req cli.DiagnosticRequest) func(cli.DiagnosticOutcome) {
	if r == nil || r.repository == nil {
		return nil
	}
	if _, global := globalCommands[req.Descriptor.ID]; global {
		return nil
	}
	target, ok := r.resolve(req)
	if !ok {
		return nil
	}
	sessionID := target.State.Identity().ID
	started := r.clock.Now()
	return func(outcome cli.DiagnosticOutcome) {
		r.append(sessionID, req.Descriptor, outcome, started)
	}
}

// resolve 按只读规则解析目标 Session。
func (r *Recorder) resolve(req cli.DiagnosticRequest) (*session.Target, bool) {
	environment := session.EnvLookup(session.NoEnvironment)
	var explicit *string
	if !req.WorkspaceOnly {
		if req.LookupEnv != nil {
			environment = req.LookupEnv
		}
		if req.Selector != nil {
			// 只要给出了位置 selector 就必须按它解析：非法值不会回退到环境变量或 workspace。
			if value, ok := req.Selector(); ok {
				explicit = &value
			}
		}
	}
	// 每次解析都用本次请求的环境构造 resolver：它只读 state/索引/绑定，不取锁，也不持有跨命令状态。
	resolver, err := session.NewResolver(session.ResolverOptions{
		Repository:  r.repository,
		Environment: environment,
		Workspaces:  r.workspaces,
	})
	if err != nil {
		return nil, false
	}
	target, err := resolver.Resolve(explicit)
	if err != nil || target == nil {
		return nil, false
	}
	return target, true
}

// append 读取最新 state 并追加一条终态事件。
//
// 命令结束后重新读 state 有两个原因：lifecycle/sourceEpoch 必须是“命令结束时”的事实，而不是开始
// 时的；state 已经不存在的命令（例如 `session kill` 成功删除了 Session）没有可写的目标，直接跳过。
// 任何读取或写入失败都不影响命令结果。
func (r *Recorder) append(sessionID string, descriptor protocol.Descriptor, outcome cli.DiagnosticOutcome, started time.Time) {
	state, err := r.repository.ReadState(sessionID)
	if err != nil || state == nil {
		return
	}
	// 时间只取一次：timestamp 与 durationMs 必须描述同一个“命令结束”时刻，否则排障时两行日志之间的
	// 时间差会被内部时钟读取代数放大。
	finished := r.clock.Now()
	event := Event{
		SchemaVersion: SchemaVersion,
		Timestamp:     session.FormatTimestamp(finished),
		W2xVersion:    r.version,
		Flavor:        r.flavor,
		Command:       Command{ID: descriptor.ID, DataVersion: descriptor.DataVersion},
		Outcome:       eventOutcome(outcome),
		DurationMs:    elapsedMilliseconds(started, finished),
		Lifecycle:     string(state.Lifecycle()),
		SourceEpoch:   sourceEpoch(state),
		Self:          r.selfMetrics(),
		WaitReason:    eventWaitReason(descriptor.ID, outcome),
	}
	_ = r.sink.Append(sessionID, event)
	invokeAfterAppend(r.afterAppend, AfterAppendInfo{FinishedAt: finished, State: state})
}

// invokeAfterAppend 调用诊断写完后的旁路钩子并吞掉 panic。
func invokeAfterAppend(hook func(AfterAppendInfo), info AfterAppendInfo) {
	if hook == nil {
		return
	}
	defer func() { _ = recover() }()
	hook(info)
}

// readSelfMetrics 用 process.SelfUsage 采集当前 w2x 进程的累计 CPU 与峰值 RSS。
func readSelfMetrics() SelfMetrics {
	usage := process.SelfUsage()
	return SelfMetrics{
		CPUMs:       usage.CPUMs,
		MaxRSSBytes: usage.MaxRSSBytes,
	}
}

// eventWaitReason 按命令 ID 白名单提取 `traffic.wait` 成功结束的封闭原因。
//
// 其他命令和失败路径一律返回空串：即便有命令误填了 WaitReason，也不会把它写进诊断日志。
func eventWaitReason(commandID string, outcome cli.DiagnosticOutcome) WaitReason {
	if commandID != waitCommandID || !outcome.Success {
		return ""
	}
	switch outcome.WaitReason {
	case cli.WaitReasonMatched:
		return WaitReasonMatched
	case cli.WaitReasonTimeout:
		return WaitReasonTimeout
	default:
		return ""
	}
}

// eventOutcome 把框架给的终态投影成事件里的 outcome。
func eventOutcome(outcome cli.DiagnosticOutcome) Outcome {
	if outcome.Success {
		return Outcome{Status: OutcomeSuccess}
	}
	return Outcome{Status: OutcomeError, Category: string(outcome.Category), Code: outcome.Code}
}

// sourceEpoch 返回当前运行实例的 incarnation；没有运行实例时为 nil。
//
// 只有 running 才代表“有一个正在运行的实例”：stopped/killing 等状态的 lastRun 只是历史摘要，
// 拿它当 epoch 会让两行不同运行期的日志看起来属于同一次运行。
func sourceEpoch(state session.State) *string {
	running, ok := state.(*session.RunningState)
	if !ok || running.CurrentRun.IncarnationID == "" {
		return nil
	}
	epoch := running.CurrentRun.IncarnationID
	return &epoch
}

// elapsedMilliseconds 把耗时折算成非负毫秒。
func elapsedMilliseconds(started, finished time.Time) int64 {
	elapsed := finished.Sub(started).Milliseconds()
	if elapsed < 0 {
		return 0
	}
	return elapsed
}

// Default 返回生产诊断钩子。
//
// 依赖在第一次 Begin 时按真实 HOME 装配：help、version、参数错误都不读 HOME，也不创建目录；装配
// 失败（例如 HOME 不可解析）一律折算成“本次不写诊断”。
func Default() cli.CommandDiagnostics { return lazyRecorder{} }

// DefaultWithAfterAppend 返回带诊断后置旁路钩子的生产诊断实现。
//
// distribution 传 nil（直接用 Default）；personal 用它复用同一次只读解析和 state 读结果。
func DefaultWithAfterAppend(hook func(AfterAppendInfo)) cli.CommandDiagnostics {
	return lazyRecorder{afterAppend: hook}
}

// lazyRecorder 是 Default 的懒装配实现。
type lazyRecorder struct {
	afterAppend func(AfterAppendInfo)
}

// Begin 见 cli.CommandDiagnostics。
func (l lazyRecorder) Begin(req cli.DiagnosticRequest) func(cli.DiagnosticOutcome) {
	recorder, err := defaultRecorderWith(l.afterAppend)
	if err != nil {
		return nil
	}
	return recorder.Begin(req)
}

// DefaultRecorder 用真实 HOME 装配生产诊断钩子。
//
// 它只构造只读端口：state 仓库、workspace discovery 与文件 sink。它不创建任何目录——目录由
// `session new` 等命令创建，诊断只在 Session 已存在时写。
func DefaultRecorder() (*Recorder, error) {
	return defaultRecorderWith(nil)
}

// defaultRecorderWith 用真实 HOME 和可选后置钩子装配生产 Recorder。
func defaultRecorderWith(afterAppend func(AfterAppendInfo)) (*Recorder, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, errors.New("diagnostics: user home directory is unavailable")
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		return nil, err
	}
	locker, err := lock.New(lock.Options{Paths: paths})
	if err != nil {
		return nil, err
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locker})
	if err != nil {
		return nil, err
	}
	bindings, err := workspace.NewRepository(paths)
	if err != nil {
		return nil, err
	}
	registry, err := workspace.NewRegistry(paths)
	if err != nil {
		return nil, err
	}
	discovery, err := workspace.NewDiscovery(workspace.OSIdentity{}, bindings, registry)
	if err != nil {
		return nil, err
	}
	return NewRecorder(Deps{
		Repository:  repository,
		Workspaces:  discovery,
		Sink:        NewFileLog(paths),
		AfterAppend: afterAppend,
	})
}
