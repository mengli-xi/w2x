package observers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// fence 原因码：写入被拒时告诉调用方“Session 已经不是注册时的那个运行实例”。
//
// 它们不是本包的公共错误码，调用方按需要折算成 `SESSION_CHANGED` / `SESSION_NOT_RUNNING` 等既有 code；
// 本包只保证原因稳定可判。
const (
	// FenceSessionMissing 表示 durable state 已经不存在（kill 或从未提交）。
	FenceSessionMissing = "SESSION_STATE_MISSING"
	// FenceSessionNotRunning 表示 Session 已不在 running 生命周期。
	FenceSessionNotRunning = "SESSION_NOT_RUNNING"
	// FenceIncarnationChanged 表示同一 Session 已经换了一代运行实例。
	FenceIncarnationChanged = "SESSION_CHANGED"
	// FenceStateUnreadable 表示 state 本身读不出来，无法证明任何结论。
	FenceStateUnreadable = "SESSION_STATE_UNREADABLE"
)

// FenceError 表示写入前的实例复核失败。
//
// 出现它时本次写入没有发生：磁盘上要么还是上一份（属于旧阶段）的文件，要么什么都没有。调用方必须
// 停止把这次观察当成“仍在运行”。
type FenceError struct {
	// Reason 是稳定原因码（Fence* 常量）。
	Reason string
	// Err 是底层读取错误，只用于 errors.Is/As，不进入输出。
	Err error
}

// Error 实现 error。
func (e *FenceError) Error() string {
	return "observers: session fence rejected the write (" + e.Reason + ")"
}

// Unwrap 返回底层错误。
func (e *FenceError) Unwrap() error { return e.Err }

// StateReader 是只读 durable state 端口。
//
// 生产实现是 *session.Repository：本包只调用 ReadState 做运行实例 fence，不写 state、不获取 mutation
// 锁。测试注入受控实现以覆盖 stopped/换代的 fence 分支，避免为了造一个 stopped state 而复制整套
// lifecycle 夹具。
type StateReader interface {
	// ReadState 返回指定 UUID 的 durable state；不存在返回 (nil, nil)。
	ReadState(sessionID string) (session.State, error)
}

// Options 是 Register 的输入。
type Options struct {
	// Paths 是 go-v1 状态布局；观察者路径从它派生，不硬编码。
	Paths storage.Paths
	// State 是只读 durable state 入口，用于写前复核 Session 仍是同一实例且 running。
	State StateReader
	// IdentityContext 只约束注册时的身份取证；nil 使用 Background，不改变 Writer 的关闭生命周期。
	IdentityContext context.Context
	// IdentityWait 注入注册身份重读的退避；nil 使用可取消 timer。
	IdentityWait func(context.Context, time.Duration) bool
	// Identity 是进程身份端口；零值使用生产实现。
	Identity process.Identity
	// Now 返回当前时刻；零值使用系统时钟。
	Now func() time.Time
	// PID 是观察者自己的进程 ID；0 表示 os.Getpid()。
	PID int
	// SessionID 是目标 Session UUID（必填）。
	SessionID string
	// Incarnation 是注册时看到的运行代次（必填）。
	Incarnation string
	// Command 是命令种类（必填，封闭集合）。
	Command Command
	// ObservationID 是本观察的不透明 ID；空串表示生成一个新的 UUID v4。
	ObservationID string
	// NewObservationID 生成 observationId；零值使用 session.NewUUIDv4。
	//
	// 测试注入确定性 ID，生产不覆盖。
	NewObservationID func() (string, error)
	// WriteInterval 是定期写入间隔；0 表示 DefaultWriteInterval。
	WriteInterval time.Duration
	// SelfMetrics 采集自身资源事实；零值使用本包的 readSelfMetrics。
	SelfMetrics func() Self
}

// Writer 是一个已注册观察者的状态文件句柄。
//
// 生命周期：Register 写入首份文档并启动定期写入；Update 只更新内存计数；SetPhase 立即落盘一次；
// Close 停止定期写入并删除文件（幂等）。并发安全。
type Writer struct {
	options Options
	paths   storage.Paths
	target  string
	started time.Time

	writeMu  sync.Mutex
	mu       sync.Mutex
	phase    Phase
	process  ProcessIdentity
	counters Counters
	closed   bool
	failure  error
	stop     chan struct{}
	done     chan struct{}
}

// Register 注册一个观察者并写入首份状态文件。
//
// 首份写入同样要过 Session 实例 fence：命令拿到 running state 之后、发布状态文件之前，Session 可能
// 已经被 stop/kill 或重启；把文件发出去会让 stats 在一段时间里报告一个不存在的观察者。
func Register(options Options) (*Writer, error) {
	if options.State == nil {
		return nil, errors.New("observers: durable state reader is required")
	}
	if !session.ValidSessionID(options.SessionID) {
		return nil, errors.New("observers: session id is not a UUID v4")
	}
	if !storage.IsUUIDv4(options.Incarnation) {
		return nil, errors.New("observers: incarnation is not a UUID v4")
	}
	if !options.Command.Valid() {
		return nil, errors.New("observers: command kind is not in the closed set")
	}
	if options.Identity == nil {
		options.Identity = process.New(process.Options{})
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.SelfMetrics == nil {
		options.SelfMetrics = readSelfMetrics
	}
	if options.PID <= 0 {
		options.PID = os.Getpid()
	}
	if options.WriteInterval <= 0 {
		options.WriteInterval = DefaultWriteInterval
	}
	observationID := options.ObservationID
	if observationID == "" {
		generate := options.NewObservationID
		if generate == nil {
			generate = session.NewUUIDv4
		}
		generated, err := generate()
		if err != nil {
			return nil, err
		}
		observationID = generated
	}
	target, err := options.Paths.ObserversFile(options.SessionID, observationID)
	if err != nil {
		return nil, err
	}
	identityCtx := options.IdentityContext
	if identityCtx == nil {
		identityCtx = context.Background()
	}
	identity, err := selfIdentity(identityCtx, options.Identity, options.PID, process.RetryOptions{Now: options.Now, Wait: options.IdentityWait})
	if err != nil {
		return nil, err
	}
	if err := ensureObserverDirectory(options.Paths, options.SessionID); err != nil {
		return nil, err
	}
	writer := &Writer{
		options: options,
		paths:   options.Paths,
		target:  target,
		started: options.Now().UTC(),
		phase:   PhasePreparing,
		process: identity,
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	writer.options.ObservationID = observationID
	if err := writer.flush(); err != nil {
		// 首份文件都没写成功：不启动后台写入，也不留下半份文件（flush 失败时目标保持原样）。
		return nil, err
	}
	go writer.run()
	return writer, nil
}

// ObservationID 返回本次观察的不透明 ID。
func (w *Writer) ObservationID() string { return w.options.ObservationID }

// Update 用调用方累计的最新计数替换内存里的计数。
//
// 它不立即落盘：定期写入会带回最新值，避免每个轮询都做一次 rename。返回的 error 是上一次定期写入
// 的 sticky 失败（例如 Session 已经换代的 fence 拒绝），调用方据此结束观察。
func (w *Writer) Update(counters Counters) error {
	w.mu.Lock()
	w.counters = counters
	failure := w.failure
	w.mu.Unlock()
	return failure
}

// SetPhase 切换阶段并立即原子写一次。
//
// 阶段变化是 stats 唯一能看到的“进度”信号，因此不等下一个 5 s 窗口。fence 拒绝时不写入并返回
// *FenceError。
func (w *Writer) SetPhase(phase Phase) error {
	if !phase.Valid() {
		return errors.New("observers: phase is not in the closed set")
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return errors.New("observers: writer is already closed")
	}
	w.phase = phase
	w.mu.Unlock()
	return w.flush()
}

// Failure 返回最近一次写入的 sticky 失败（成功后清空）。
func (w *Writer) Failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failure
}

// Close 停止定期写入并删除状态文件；幂等。
//
// 正常结束、取消和失败都走同一条路径：残留文件只应来自被 kill -9 的进程，那种文件 stats 报 gone，
// 由 `session kill` 的 runtime 批次清理。
func (w *Writer) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	close(w.stop)
	done := w.done
	w.mu.Unlock()
	<-done
	return w.removeStateFile()
}

// run 是定期写入循环。
//
// 它只做一件事：到点调用 flush；失败记录成 sticky failure，由调用方下一次 Update/SetPhase 看到。
// 关闭信号与 flush 之间用 writeMu 串行，保证 Close 删除文件之后不会有写入把文件重新创建出来。
func (w *Writer) run() {
	defer close(w.done)
	ticker := time.NewTicker(w.options.WriteInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			_ = w.flush()
		}
	}
}

// flush 原子写入当前快照。
//
// 顺序固定：取 writeMu（保证快照与写入不被交叉）→ 取内存快照 → 编码并校验 4 KiB 上限 → 带 fence 的
// 原子写。fence 在 rename 之前执行，失败时目标文件保持上一份内容。
func (w *Writer) flush() error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	state := State{
		SchemaVersion: SchemaVersion,
		ObservationID: w.options.ObservationID,
		SessionID:     w.options.SessionID,
		Incarnation:   w.options.Incarnation,
		Command:       w.options.Command,
		Phase:         w.phase,
		Process:       w.process,
		StartedAt:     session.FormatTimestamp(w.started),
		UpdatedAt:     session.FormatTimestamp(w.options.Now().UTC()),
		Counters:      w.counters,
		Self:          w.options.SelfMetrics(),
	}
	w.mu.Unlock()
	data, err := encodeState(state)
	if err != nil {
		w.record(err)
		return err
	}
	if err := storage.AtomicWritePrivateFileGuarded(w.target, data, w.checkFence); err != nil {
		w.record(err)
		return err
	}
	w.record(nil)
	return nil
}

// record 记录 sticky 失败；成功后清空。
func (w *Writer) record(err error) {
	w.mu.Lock()
	w.failure = err
	w.mu.Unlock()
}

// checkFence 复核 Session 仍是注册时的 running 实例。
//
// 只读 durable state：不获取 mutation 锁、不写文件、不探测 Whistle。state 消失意味着 kill 已经提交或
// state 从未提交，两种情况都不能再写；读取失败也无法证明结论，同样拒绝。
func (w *Writer) checkFence() error {
	state, err := w.options.State.ReadState(w.options.SessionID)
	if err != nil {
		return &FenceError{Reason: FenceStateUnreadable, Err: err}
	}
	if state == nil {
		return &FenceError{Reason: FenceSessionMissing}
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		return &FenceError{Reason: FenceSessionNotRunning}
	}
	if running.CurrentRun.IncarnationID != w.options.Incarnation {
		return &FenceError{Reason: FenceIncarnationChanged}
	}
	return nil
}

// removeStateFile 删除本观察的状态文件。
//
// 只删除非符号链接的普通文件：路径被换成链接或目录时保持原样并报错，不做“看起来像我的文件”的猜测。
func (w *Writer) removeStateFile() error {
	info, err := storage.LstatIfPresent(w.target)
	if err != nil {
		return err
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errors.New("observers: state file was replaced by an unsafe entry")
	}
	if err := os.Remove(w.target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return storage.SyncDirectory(filepath.Dir(w.target))
}

// ensureObserverDirectory 创建 `runtime/observers/<sessionUUID>` 目录链。
//
// 每一级都是 w2x owned 目录：已存在的符号链接或非目录立即失败，绝不沿链接写入。目录保留到
// `session kill`：正常关闭只删文件，避免多个并发观察者在目录回收上互相竞争。
func ensureObserverDirectory(paths storage.Paths, sessionID string) error {
	if err := paths.EnsureRoot(); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(paths.RuntimeRoot()); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(paths.ObserversRoot()); err != nil {
		return err
	}
	directory, err := paths.ObserversDirectory(sessionID)
	if err != nil {
		return err
	}
	return storage.EnsurePrivateChildDirectory(directory)
}
