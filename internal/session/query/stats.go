package query

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/observers"
	"w2x/internal/whistle/proc"
)

// 本文件实现只读 `session stats`（ADR 0019 R32/R33）。
//
// 它是 unary 性能快照：Whistle 进程树的大小/CPU/RSS，加上每个正在运行的观察命令自己的状态文件内容
// 与 liveness。它不并进 `session status`——status 不该为了 CPU 窗口多等约 1 s——也不写任何状态：
// 不获取 mutation 锁、不删除 gone 的状态文件、不 probe/修复 Whistle。

// 与 stats 相关的稳定错误码。
const (
	// CodeStatsUnavailable 表示无法取得可信的运行期性能事实。
	CodeStatsUnavailable = "SESSION_STATS_UNAVAILABLE"
	// CodeNotRunning 表示目标 Session 不在 running 生命周期。
	//
	// 与 traffic/rules/values/record 的 `SESSION_NOT_RUNNING` 是同一个稳定码；这里不额外造一个同义码。
	CodeNotRunning = session.CodeNotRunning
	// CodeBusy 表示目标正处于 lifecycle 过渡中；stats 不等待收敛。
	CodeBusy = "SESSION_BUSY"
	// CodeWhistlePIDNotFound 表示 durable state 记录的 Whistle 主进程 PID 不在当前进程表里。
	//
	// stats 不做所有权证明，只报告“该 PID 未出现在进程表里”；不声称 Whistle 已停止、Session 已损坏，
	// 也不声称发现了 PID 复用。
	CodeWhistlePIDNotFound = "SESSION_WHISTLE_PID_NOT_FOUND"
)

// DefaultStatsCPUWindow 是 CPU 窗口占用的采样间隔（ADR 0019 R32：约 1 s）。
const DefaultStatsCPUWindow = time.Second

// StatsInput 是 `session stats` 的输入。
type StatsInput struct {
	// Session 是显式 positional selector；nil 表示按 W2X_SESSION / attachment 解析。
	Session *string
}

// StatsResult 是一次成功 stats 查询的事实。
type StatsResult struct {
	// Data 是 `session.stats` 的 data。
	Data StatsData
	// Warnings 是非致命诊断，例如主进程 PID 不在进程表里。
	Warnings []protocol.Warning
}

// StatsData 是 `session.stats` 的完整输出。
type StatsData struct {
	// Session 是目标身份与运行代次。
	Session StatsSession `json:"session"`
	// SampledAt 是 CPU 窗口结束、观察者文件读完之后的采样时间。
	SampledAt string `json:"sampledAt"`
	// Whistle 是 Whistle 主进程与其进程树的事实。
	Whistle StatsWhistle `json:"whistle"`
	// Observers 是全部状态文件，按文件名升序。
	Observers []StatsObserver `json:"observers"`
	// Totals 是活着的观察者的汇总计数。
	Totals StatsTotals `json:"totals"`
}

// StatsSession 是 stats 的身份投影。
type StatsSession struct {
	// ID 是不可变 UUID。
	ID string `json:"id"`
	// Name 是 user-facing alias。
	Name string `json:"name"`
	// Incarnation 是当前运行代次。
	Incarnation string `json:"incarnation"`
}

// StatsWhistle 是 Whistle 进程树的事实。
//
// CPU 与 RSS 只描述主进程（控制 API 报告的那个 PID）；processCount 是含 pfork 子孙的整棵树大小。
// 两个量纲故意分开：C7 基线（get-data 契约 §15.7）测的是主进程 CPU，把子孙 CPU 加进来会让报告与
// 基线不可比。
type StatsWhistle struct {
	// PID 是 durable run identity 里的 Whistle 主进程 PID。
	PID int `json:"pid"`
	// ProcessCount 是该 PID 加全部子孙的数量；主进程不在进程表里时为 0。
	ProcessCount int `json:"processCount"`
	// CPU 是两次采样算出的累计与窗口占用。
	CPU StatsCPU `json:"cpu"`
	// RSSBytes 是主进程常驻内存；主进程不在进程表里时为 null。
	RSSBytes *int64 `json:"rssBytes"`
}

// StatsCPU 是 CPU 采样事实。
type StatsCPU struct {
	// CumulativeMs 是窗口结束时主进程的累计 CPU 时间（毫秒）；取不到为 null。
	CumulativeMs *int64 `json:"cumulativeMs"`
	// Percent 是 `(第二次累计 - 第一次累计) / windowMs * 100`，即单核占用百分比。
	//
	// 多线程进程可以超过 100。任一次采样缺主进程、或累计值回退（PID 复用）时为 null：这两种情况
	// 都不能用 0 冒充“没有消耗 CPU”。
	Percent *float64 `json:"percent"`
	// WindowMs 是两次采样之间的名义窗口长度（毫秒），与 help 里写明的窗口一致。
	WindowMs int64 `json:"windowMs"`
}

// StatsObserver 是一个状态文件的事实。
type StatsObserver struct {
	// ObservationID 是文件名里的观察 ID；文件名不合法时为空串。
	ObservationID string `json:"observationId"`
	// Status 是 alive/gone/corrupt。
	Status string `json:"status"`
	// Reason 是 gone/corrupt 的稳定原因；alive 时省略。
	Reason string `json:"reason,omitempty"`
	// Observation 是解析成功时的文件内容；corrupt 时省略。
	Observation *observers.State `json:"observation,omitempty"`
}

// StatsTotals 是活着的观察者的汇总。
//
// 只汇总 alive 条目：gone/corrupt 的计数可能属于另一个会话或上一个进程，把它们加进“当前正在跑的
// 观察”会夸大事实。数量本身在 totals 里单独给出，不隐藏。
type StatsTotals struct {
	// AliveObservers 是 alive 条目数。
	AliveObservers int `json:"aliveObservers"`
	// GoneObservers 是 gone 条目数。
	GoneObservers int `json:"goneObservers"`
	// CorruptObservers 是 corrupt 条目数。
	CorruptObservers int `json:"corruptObservers"`
	// Polls 是 alive 观察者的轮询次数合计。
	Polls int64 `json:"polls"`
	// BytesRead 是 alive 观察者读取字节合计。
	BytesRead int64 `json:"bytesRead"`
	// DecodeMs 是 alive 观察者解码耗时合计。
	DecodeMs int64 `json:"decodeMs"`
	// EvalMs 是 alive 观察者求值耗时合计。
	EvalMs int64 `json:"evalMs"`
	// Candidates 是 alive 观察者当前候选数合计。
	Candidates int `json:"candidates"`
	// Targets 是 alive 观察者当前目标数合计。
	Targets int `json:"targets"`
	// Delivered 是 alive 观察者已交付结果合计。
	Delivered int `json:"delivered"`
}

// ProcessSampler 是只读进程表采样端口。
//
// 生产实现是 `proc.PSSampler`（`ps -axo pid=,ppid=,rss=,time=`）。返回 error 时调用方必须报失败，
// 不能把 error 当成“没有进程”。
type ProcessSampler interface {
	// Sample 返回同一时点的进程行。
	Sample(ctx context.Context) ([]proc.ProcessRow, error)
}

// Stats 执行一次只读性能采样。
//
// 步骤固定：解析目标 → 要求 running → 采样进程表 → 等一个 CPU 窗口 → 再采样 → 读观察者文件 →
// 生成汇总。观察者文件在进程表采样之后读，因此 `sampledAt` 不比进程数据早。
func (u *UseCase) Stats(ctx context.Context, input StatsInput) (StatsResult, error) {
	target, err := u.resolver.Resolve(input.Session)
	if err != nil {
		return StatsResult{}, err
	}
	running, err := requireRunning(target.State)
	if err != nil {
		return StatsResult{}, err
	}
	pid := running.CurrentRun.APIPID
	first, err := u.deps.Processes.Sample(ctx)
	if err != nil {
		return StatsResult{}, statsUnavailableError("PROCESS_TABLE_UNAVAILABLE",
			"The local process table could not be sampled")
	}
	window := u.deps.Limits.StatsCPUWindow
	if err := u.deps.Sleep(ctx, window); err != nil {
		return StatsResult{}, cancelledError(string(session.StatusRunning))
	}
	second, err := u.deps.Processes.Sample(ctx)
	if err != nil {
		return StatsResult{}, statsUnavailableError("PROCESS_TABLE_UNAVAILABLE",
			"The local process table could not be sampled")
	}
	entries, err := u.readObservers(target.State.Identity().ID)
	if err != nil {
		return StatsResult{}, err
	}
	data := StatsData{
		Session: StatsSession{
			ID:          target.State.Identity().ID,
			Name:        target.State.Identity().Name,
			Incarnation: running.CurrentRun.IncarnationID,
		},
		SampledAt: u.now(),
		Whistle:   whistleStats(pid, first, second, window),
		Observers: make([]StatsObserver, 0, len(entries)),
		Totals:    StatsTotals{},
	}
	for _, entry := range entries {
		data.Observers = append(data.Observers, projectObserver(entry))
		if entry.Status != observers.StatusAlive || entry.State == nil {
			switch entry.Status {
			case observers.StatusGone:
				data.Totals.GoneObservers++
			case observers.StatusCorrupt:
				data.Totals.CorruptObservers++
			}
			continue
		}
		data.Totals.AliveObservers++
		data.Totals.Polls += entry.State.Counters.Polls
		data.Totals.BytesRead += entry.State.Counters.BytesRead
		data.Totals.DecodeMs += entry.State.Counters.DecodeMs
		data.Totals.EvalMs += entry.State.Counters.EvalMs
		data.Totals.Candidates += entry.State.Counters.Candidates
		data.Totals.Targets += entry.State.Counters.Targets
		data.Totals.Delivered += entry.State.Counters.Delivered
	}
	var warnings []protocol.Warning
	if data.Whistle.ProcessCount == 0 {
		// stats 不做所有权证明：只说明 state 记的 PID 不在进程表里，并提示后续可能需要的生命周期命令。
		warnings = append(warnings, protocol.Warning{
			Code:    CodeWhistlePIDNotFound,
			Message: "The Whistle main PID recorded in session state is not in the process table; the session may need session stop and session start, or session kill.",
			Details: protocol.Object{"sessionId": target.State.Identity().ID, "pid": pid},
		})
	}
	return StatsResult{Data: data, Warnings: warnings}, nil
}

// readObservers 枚举该 Session 的状态文件。
//
// 只读：gone 的文件保持原样（清理属于 `session kill` 的 runtime 批次）。目录本身不安全或条目过多
// 时失败，不把“无法解释的目录”当成没有观察者。
func (u *UseCase) readObservers(sessionID string) ([]observers.Entry, error) {
	reader, err := observers.NewReader(observers.ReaderDeps{
		Paths:    u.deps.Paths,
		Identity: u.deps.Identity,
	})
	if err != nil {
		return nil, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session observer state reader is not available", nil)
	}
	entries, err := reader.Read(sessionID)
	if err != nil {
		reason := "OBSERVERS_READ_FAILED"
		switch {
		case errors.Is(err, observers.ErrDirectoryInvalid):
			reason = "OBSERVERS_DIRECTORY_INVALID"
		case errors.Is(err, observers.ErrDirectoryLimitExceeded):
			reason = "OBSERVERS_DIRECTORY_TOO_LARGE"
		}
		return nil, statsUnavailableError(reason, "Session observer state files could not be enumerated")
	}
	return entries, nil
}

// projectObserver 把 reader 条目投影成输出形状。
func projectObserver(entry observers.Entry) StatsObserver {
	projected := StatsObserver{
		ObservationID: entry.ObservationID,
		Status:        string(entry.Status),
	}
	if entry.Reason != "" {
		projected.Reason = string(entry.Reason)
	}
	projected.Observation = entry.State
	return projected
}

// requireRunning 要求目标处于 running 生命周期。
//
// 过渡态与 needs-recovery 用既有稳定码区分：stats 既不等待收敛也不修复，只告诉 Agent 现在不能采样。
func requireRunning(state session.State) (*session.RunningState, error) {
	if running, ok := state.(*session.RunningState); ok {
		return running, nil
	}
	meta := state.Identity()
	details := protocol.Object{"sessionId": meta.ID, "lifecycle": string(state.Lifecycle())}
	switch state.(type) {
	case *session.StoppedState:
		return nil, protocol.NewError(protocol.CategoryOperational, CodeNotRunning,
			"Session is not running", details).WithHints(protocol.Hint{
			Code:    CodeStart,
			Kind:    protocol.HintRecovery,
			Message: "Start the session before sampling runtime statistics.",
			Command: protocol.HintCommandOrNil([]string{"session", "start"}, meta.ID),
		})
	case *session.RecoveringNewState, *session.RecoveringStartState, *session.RecoveringStopState:
		return nil, protocol.NewError(protocol.CategoryOperational, CodeNeedsRecovery,
			"Session requires lifecycle recovery before it can be sampled", details)
	default:
		return nil, protocol.NewError(protocol.CategoryOperational, CodeBusy,
			"Session is in a transitional lifecycle", details)
	}
}

// whistleStats 计算 Whistle 进程树事实。
//
// 主进程不在快照里时 processCount=0、CPU/RSS 为 null：那是“进程不在了”，不是“零消耗”。
func whistleStats(pid int, first, second []proc.ProcessRow, window time.Duration) StatsWhistle {
	stats := StatsWhistle{PID: pid, CPU: StatsCPU{WindowMs: window.Milliseconds()}}
	if row, present := findProcess(second, pid); present {
		stats.ProcessCount = 1 + len(proc.CollectDescendants(second, pid))
		rss := row.RSSBytes
		stats.RSSBytes = &rss
		cumulative := row.CPUTimeMs
		stats.CPU.CumulativeMs = &cumulative
	}
	firstRow, firstPresent := findProcess(first, pid)
	secondRow, secondPresent := findProcess(second, pid)
	if firstPresent && secondPresent && window.Milliseconds() > 0 {
		delta := secondRow.CPUTimeMs - firstRow.CPUTimeMs
		if delta >= 0 {
			percent := math.Round(float64(delta)/float64(window.Milliseconds())*10000) / 100
			stats.CPU.Percent = &percent
		}
	}
	return stats
}

// findProcess 返回进程表里指定 PID 的行。
func findProcess(rows []proc.ProcessRow, pid int) (proc.ProcessRow, bool) {
	for _, row := range rows {
		if row.PID == pid {
			return row, true
		}
	}
	return proc.ProcessRow{}, false
}

// statsUnavailableError 构造“采样无法完成”的稳定错误。
func statsUnavailableError(reason, message string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeStatsUnavailable, message,
		protocol.Object{"reasonCode": reason})
}

// RenderStats 把 stats 数据渲染成 text 格式。
//
// 文本与 JSON 表达同一组事实：null 写成 `unknown`（而不是 0），gone/corrupt 条目各占一行并带原因，
// 末尾按统一格式输出非致命 warning。
func RenderStats(data StatsData, warnings ...protocol.Warning) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "Session: %s (%s)\n", data.Session.Name, data.Session.ID)
	fmt.Fprintf(&builder, "Incarnation: %s\n", data.Session.Incarnation)
	fmt.Fprintf(&builder, "Sampled: %s\n", data.SampledAt)
	fmt.Fprintf(&builder, "Whistle: pid %d, %d processes, CPU %s (%s), RSS %s\n",
		data.Whistle.PID, data.Whistle.ProcessCount,
		formatOptionalMs(data.Whistle.CPU.CumulativeMs),
		formatOptionalPercent(data.Whistle.CPU.Percent),
		formatOptionalBytes(data.Whistle.RSSBytes))
	fmt.Fprintf(&builder, "CPU window: %d ms\n", data.Whistle.CPU.WindowMs)
	fmt.Fprintf(&builder, "Observers: %d alive, %d gone, %d corrupt\n",
		data.Totals.AliveObservers, data.Totals.GoneObservers, data.Totals.CorruptObservers)
	for _, observer := range data.Observers {
		if observer.Status != string(observers.StatusAlive) || observer.Observation == nil {
			fmt.Fprintf(&builder, "  %s %s (%s)\n", observer.Status, observerIDText(observer), reasonText(observer))
			continue
		}
		state := observer.Observation
		fmt.Fprintf(&builder,
			"  alive %s %s phase=%s polls=%d bytesRead=%d decodeMs=%d evalMs=%d candidates=%d targets=%d delivered=%d self(cpu=%s rss=%s goroutines=%s fds=%s)\n",
			observer.ObservationID, state.Command, state.Phase,
			state.Counters.Polls, state.Counters.BytesRead, state.Counters.DecodeMs, state.Counters.EvalMs,
			state.Counters.Candidates, state.Counters.Targets, state.Counters.Delivered,
			formatOptionalMs(state.Self.CPUMs), formatOptionalBytes(state.Self.RSSBytes),
			formatOptionalInt(state.Self.Goroutines), formatOptionalInt(state.Self.FDs))
	}
	fmt.Fprintf(&builder, "Totals (alive only): polls=%d bytesRead=%d decodeMs=%d evalMs=%d candidates=%d targets=%d delivered=%d\n",
		data.Totals.Polls, data.Totals.BytesRead, data.Totals.DecodeMs, data.Totals.EvalMs,
		data.Totals.Candidates, data.Totals.Targets, data.Totals.Delivered)
	for _, warning := range warnings {
		fmt.Fprintf(&builder, "Warning [%s]: %s\n", warning.Code, warning.Message)
	}
	return builder.String()
}

// observerIDText 返回条目的可读标识；文件名不合法时用占位符而不是空串。
func observerIDText(observer StatsObserver) string {
	if observer.ObservationID == "" {
		return "<invalid-file-name>"
	}
	return observer.ObservationID
}

// reasonText 返回 gone/corrupt 的原因文本。
func reasonText(observer StatsObserver) string {
	if observer.Reason == "" {
		return "unknown"
	}
	return observer.Reason
}

// formatOptionalMs 渲染可空毫秒值。
func formatOptionalMs(value *int64) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d ms", *value)
}

// formatOptionalPercent 渲染可空百分比（单核）。
func formatOptionalPercent(value *float64) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.2f%% of one core", *value)
}

// formatOptionalBytes 渲染可空字节数。
func formatOptionalBytes(value *int64) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d bytes", *value)
}

// formatOptionalInt 渲染可空整数。
func formatOptionalInt(value *int) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d", *value)
}

// sleepContext 等待一个 CPU 窗口，或在 ctx 结束时提前返回。
//
// 用 timer 而不是 time.Sleep：取消（SIGINT/SIGTERM）必须立刻结束这约 1 s 的等待，而不是让命令
// 无视取消继续采样。
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
