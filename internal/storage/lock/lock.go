// Package lock 实现 w2x 本地 mutation 目录锁。
//
// 一把锁就是一个 canonical 私有目录：mkdir 成功即持有，随后在目录内发布 owner.json 记录持有者身份
// （PID + 进程 birth token + operation）。它只保护单次状态变更事务，不贯穿 session 生命周期。
//
// stale 回收不能简单“看到就删”：两个竞争者可能同时判定同一把锁过期，也可能在删除与新建之间互相
// 覆盖。使用 pending/quarantine 方案：
//
//   - 获取前先在 locks/.artifacts/<resource-hash>/ 下发布自己的 `<ownerToken>.pending`，作为“我正在
//     获取”的可验证证据；
//   - canonical 目录 mkdir 成功后，用 `O_CREAT|O_EXCL`（create-if-absent）把 owner 发布进去；
//     rename/覆盖写会把并发回收后重建目录的 owner 顶掉，因此发布必须是 no-replace；
//   - 回收 stale 锁时把候选目录原子 rename 到随机 `<token>.quarantine`（Release 用的是自己 owner 的
//     `<ownerToken>.quarantine`），再用 dev/ino 与 ownerToken 回读校验；只有确认仍是当初那份证据才
//     删除，否则还原。
//
// 这样两个竞争者不会互删，也不会删除后来者新建的锁。包内不吞掉释放失败：Release 返回带类型的结果，
// 由调用方决定是否降级成 warning。
//
// 在这些证据之外，每个 canonical resource 还有一把跨进程排队闸门（locks/.gates/<resource-hash>.gate，
// flock 独占）：Acquire 先拿闸门再走 pending/canonical/postcheck，闸门持有到 Release。它只消除“同时
// 争”，不替代锁——同一时刻只有一个进程发布 pending，因此 artifact 检查不会让并发变更命令全部让位。
package lock

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// DefaultWaitBudget 是命令层统一的锁等待预算。
//
// 闸门消除了“同时起步的竞争者互相让位”，正常冲突只差一次临界区（常见几十毫秒到几百毫秒）；10 秒
// 留给一次较慢的 Whistle 物化或 stop，同时保证命令不会无限挂起。命令层装配 Locker 时使用这个默认值，
// 不在各命令里散落常量。
const DefaultWaitBudget = 10 * time.Second

// 拿到闸门后重试 canonical 获取的退避间隔。
//
// 拿到闸门时同资源已没有其他“带闸门”的 writer，剩下的 busy 只可能来自旧版本进程或未过宽限期的
// leftover artifact，因此退避不需要很密；上限 250ms 让长时间占用的 owner 不会带来空转。
const (
	acquireRetryInitial = 25 * time.Millisecond
	acquireRetryMax     = 250 * time.Millisecond
)

// Clock 提供可注入的当前时间。
//
// 生产使用系统时钟；测试注入固定时钟，避免为了验证 10 秒宽限而真的等待。
type Clock interface {
	Now() time.Time
}

// systemClock 是生产时钟。
type systemClock struct{}

// Now 返回当前时间。
func (systemClock) Now() time.Time { return time.Now() }

// Options 是 Locker 的依赖注入点。
type Options struct {
	// IdentityWait 注入身份重读退避；nil 使用可取消 timer。
	IdentityWait func(context.Context, time.Duration) bool
	// Paths 是状态布局；必须由 storage.NewPaths 构造。
	Paths storage.Paths
	// Clock 默认系统时钟。
	Clock Clock
	// Identity 默认用本机平台 adapter 观察进程身份。
	Identity process.Identity
	// PID 是持有者 PID；0 表示当前进程。注入非法值时 acquire 返回身份不可用。
	PID int
	// NewToken 默认生成随机 UUID v4；它同时用于 ownerToken 与 quarantine token。
	NewToken func() (string, error)
	// WaitBudget 是“等闸门 + 重试 canonical”共享的有界等待预算。
	//
	// 0 表示使用 DefaultWaitBudget；负值表示完全不等待（只尝试一次），只用于单元测试与已确认不需要
	// 排队的内部路径。命令层装配时必须使用默认预算，否则并发变更命令会退回“立即 SESSION_LOCKED”。
	WaitBudget time.Duration
	// WaitContext 是命令级取消源，通常是 CLI 的 ctx。
	//
	// 锁在领域层深处获取，那些函数只做本地状态 I/O、不接收 ctx；而 Locker 每次命令执行只构造一次，
	// 因此取消源绑在构造处：等待期间 ctx 取消立即返回 CLI_COMMAND_CANCELLED，不用把 ctx 穿过一长串
	// 与等待无关的签名。nil 表示等待不可取消。
	WaitContext context.Context
	// WriteOwner 覆盖 pending owner 文件的写入口，仅供测试注入写入失败。
	WriteOwner func(target string, data []byte) error
	// BeforePublish 在 pending 发布之后、竞争 canonical 之前被调用，仅供测试注入竞态。
	BeforePublish func(pendingPath string) error
	// BeforeOwnerPublish 在 canonical 目录 mkdir 成功之后、发布 owner 之前被调用。
	//
	// 仅供测试注入“发布前目录被别人回收并重建”的窗口；返回值非 nil 时 acquisition 失败。
	BeforeOwnerPublish func(lockPath string) error
	// AfterOwnerPublish 在 canonical owner 发布之后、pending 清理与效果复核之前被调用。
	//
	// 仅供测试注入“发布后出现 live artifact”的窗口；返回值非 nil 时 acquisition 失败。
	AfterOwnerPublish func(lockPath string) error
	// AfterQuarantineMove 在候选目录成功 rename 到随机 quarantine 之后被调用。
	//
	// 仅供测试注入“quarantine 回读失败/还原失败”的场景；返回值非 nil 时按 IO 失败处理。
	AfterQuarantineMove func(quarantinePath string) error
	// BeforeArtifactInspect 在 artifact 目录枚举完成之后、逐条回读之前被调用。
	//
	// 仅供测试注入“别的 writer 在 ReadDir 与 AssertDirectory 之间收走自己的 artifact”的窗口；
	// 返回值非 nil 时扫描以该 IO 原因失败。
	BeforeArtifactInspect func(artifactPath string) error
}

// selfIdentity 只记录本进程成功采集的已知 birth token，绝不缓存 unknown 或其他 PID。
type selfIdentity struct {
	pid         int
	observation process.Observation
}

// Locker 是本地 mutation 目录锁的实现；只缓存自身不可变身份，不缓存锁 owner 的存活结论。
type Locker struct {
	self atomic.Pointer[selfIdentity]
	// selfRead 串行化首次采集；等待者仍能按自己的 context 取消，不重复启动平台命令。
	selfRead              chan struct{}
	identityWait          func(context.Context, time.Duration) bool
	paths                 storage.Paths
	clock                 Clock
	identity              process.Identity
	pid                   int
	newToken              func() (string, error)
	writeOwner            func(target string, data []byte) error
	waitBudget            time.Duration
	waitContext           context.Context
	beforePublish         func(pendingPath string) error
	beforeOwnerPublish    func(lockPath string) error
	afterOwnerPublish     func(lockPath string) error
	afterQuarantineMove   func(quarantinePath string) error
	beforeArtifactInspect func(artifactPath string) error
}

// Handle 是一次成功获取的锁；Effect 边界上必须用 AssertOwned 复核。
type Handle struct {
	// Resource 是锁资源。
	Resource storage.LockResource
	// Operation 是 owner 里的 mutation 标签。
	Operation Operation
	// OperationID 是 owner 里的操作 ID。
	OperationID string
	// OwnerToken 是 owner 里的随机 token。
	OwnerToken string

	lockPath      string
	directoryInfo os.FileInfo
	// gate 是该资源的排队闸门，持有到 Release；nil 表示平台不支持 flock。
	gate *resourceGate
}

// LockPath 返回 canonical 锁目录路径，供诊断与同一进程内的路径断言使用。
func (h *Handle) LockPath() string { return h.lockPath }

// releaseGate 释放本次获取持有的排队闸门。
//
// 闸门只负责排队、与 canonical 证据无关，因此无论 canonical 释放是否成功都必须释放它：否则本进程
// 会一直占着该资源的队列直到退出，其他进程再也不可能拿到锁。
func (h *Handle) releaseGate() {
	if h == nil || h.gate == nil {
		return
	}
	h.gate.release()
	h.gate = nil
}

// ReleaseReason 是释放失败的稳定原因。
type ReleaseReason string

const (
	// ReleaseOwnerMismatch 表示 owner 或目录身份已不再属于该 handle。
	ReleaseOwnerMismatch ReleaseReason = "OWNER_MISMATCH"
	// ReleaseIOFailed 表示移动/删除/回读失败。
	ReleaseIOFailed ReleaseReason = "IO_FAILED"
	// ReleaseQuarantineRestoreFailed 表示 quarantine 回读不匹配且无法还原 canonical；quarantine 被保留。
	ReleaseQuarantineRestoreFailed ReleaseReason = "QUARANTINE_RESTORE_FAILED"
)

// ReleaseResult 是释放结果；Released 为 false 时调用方必须把它转成 warning 或 residual，不能忽略。
type ReleaseResult struct {
	// Released 表示锁目录已被确认删除。
	Released bool
	// Reason 只在 Released 为 false 时有效。
	Reason ReleaseReason
	// Quarantine 在 Reason 为 QUARANTINE_RESTORE_FAILED 时给出被保留的 quarantine 目录 basename。
	//
	// 它用于诊断和人工清理；不包含 canonical 绝对路径之外的敏感信息。
	Quarantine string
}

// New 构造 Locker。
func New(options Options) (*Locker, error) {
	if options.Paths.Root() == "" {
		return nil, errors.New("lock: storage paths are required")
	}
	clock := options.Clock
	if clock == nil {
		clock = systemClock{}
	}
	identity := options.Identity
	if identity == nil {
		identity = process.New(process.Options{})
	}
	newToken := options.NewToken
	if newToken == nil {
		newToken = newUUIDv4
	}
	writeOwner := options.WriteOwner
	if writeOwner == nil {
		writeOwner = writePendingOwner
	}
	waitBudget := options.WaitBudget
	if waitBudget == 0 {
		waitBudget = DefaultWaitBudget
	}
	waitContext := options.WaitContext
	if waitContext == nil {
		waitContext = context.Background()
	}
	return &Locker{
		selfRead:              make(chan struct{}, 1),
		paths:                 options.Paths,
		clock:                 clock,
		identityWait:          options.IdentityWait,
		identity:              identity,
		pid:                   options.PID,
		newToken:              newToken,
		writeOwner:            writeOwner,
		waitBudget:            waitBudget,
		waitContext:           waitContext,
		beforePublish:         options.BeforePublish,
		beforeOwnerPublish:    options.BeforeOwnerPublish,
		afterOwnerPublish:     options.AfterOwnerPublish,
		afterQuarantineMove:   options.AfterQuarantineMove,
		beforeArtifactInspect: options.BeforeArtifactInspect,
	}, nil
}

// WaitBudget 返回本 Locker 生效的等待预算（负值表示不等待），供生产装配测试核对。
func (l *Locker) WaitBudget() time.Duration { return l.waitBudget }

// ownerMatcher 判断 quarantine 回读到的 owner 是否仍是当初那份证据。
//
// nil 实参表示目录里没有 owner。调用方必须用它明确表达“必须没有 owner”还是“必须是我们 token 的
// owner”：两者混淆会让 abort 在 owner 已写出、但发布调用仍报错时把 canonical 目录误判成别人的锁
// 而留在原地，调用方以为没拿到锁、实际锁还在。
type ownerMatcher func(stored *owner) bool

// noOwner 要求目录内没有 owner，只用于尚未写出 owner 的目录。
func noOwner(stored *owner) bool { return stored == nil }

// ownerTokenIs 要求目录内的 owner 属于指定 token。
func ownerTokenIs(token string) ownerMatcher {
	return func(stored *owner) bool { return stored != nil && stored.OwnerToken == token }
}

// noOwnerOrToken 允许 owner 缺失，或属于指定 token。
//
// 它用于“发布 owner 的调用返回失败、但 owner 可能已经落盘”的收尾：目录已按 dev/ino 证明是本次
// mkdir 的那一个，因此其中任何 owner 都只可能是本次写入的 token 或完全没写出来。
func noOwnerOrToken(token string) ownerMatcher {
	return func(stored *owner) bool { return stored == nil || stored.OwnerToken == token }
}

// ownerPID 返回本次获取使用的 PID。
func (l *Locker) ownerPID() int {
	if l.pid != 0 {
		return l.pid
	}
	return os.Getpid()
}

// cachedSelf 返回同一存活进程的不可变 birth 证据；注入的其他 PID 不能享用此保证。
func (l *Locker) cachedSelf(pid int) *selfIdentity {
	cached := l.self.Load()
	if cached != nil && cached.pid == pid && pid == os.Getpid() {
		return cached
	}
	return nil
}

// observeOwner 只缓存成功且 scheme 已知的自身身份。PID 在本进程仍执行 Go 代码时不会被复用，
// 因此后续 acquire 与自身 artifact 的 stale 检查可复用它；其他进程仍逐次取证。
func (l *Locker) observeOwner(ctx context.Context, pid int) process.Observation {
	if cached := l.cachedSelf(pid); cached != nil {
		return cached.observation
	}
	if pid != os.Getpid() {
		return process.ObserveWithRetry(ctx, l.identity, pid, process.RetryOptions{Now: l.clock.Now, Wait: l.identityWait}).Observation
	}
	// 等首次采集和本次重读共享同一上限；持续 unknown 时不能在其他调用后面无限等下去。
	readCtx, cancel := context.WithTimeout(ctx, process.IdentityReadBudget)
	defer cancel()
	select {
	case <-readCtx.Done():
		return process.Unknown(process.ReasonTimeout)
	case l.selfRead <- struct{}{}:
	}
	defer func() { <-l.selfRead }()
	if readCtx.Err() != nil {
		return process.Unknown(process.ReasonTimeout)
	}
	if cached := l.cachedSelf(pid); cached != nil {
		return cached.observation
	}
	observation := process.ObserveWithRetry(readCtx, l.identity, pid, process.RetryOptions{Now: l.clock.Now, Wait: l.identityWait}).Observation
	if readCtx.Err() == nil && observation.Status == process.StatusLive && process.ParseProcessStartID(observation.ProcessStartID).Status == process.TokenKnown {
		l.self.Store(&selfIdentity{pid: pid, observation: observation})
	}
	return observation
}

// Acquire 在有界预算内排队获取一把锁。
//
// 顺序：校验参数与自身身份 → 建布局 → 拿该资源的跨进程排队闸门 → 发布 pending 并竞争 canonical。
// 拿到闸门后同资源不再有第二个“带闸门”的 writer，因此 artifact precheck/postcheck 不会再让同时起步
// 的竞争者互相撤回；闸门只消除同时争，owner 证明、quarantine、stale 回收与 effect fence 语义都不变
// ——旧版本进程绕过闸门时，canonical 检查仍是最后防线。
//
// 发布任何 canonical 证据之前必须先拿到自己的 processStartId：拿不到就返回
// SESSION_PROCESS_IDENTITY_UNAVAILABLE，绝不写一个缺少 token 或只含 PID 的 owner。等待预算用尽仍
// 拿不到锁时返回 SESSION_LOCKED 并在 details.waitedMs 给出等待时长；等待期间 Options.WaitContext
// 取消则返回 CLI_COMMAND_CANCELLED。
func (l *Locker) Acquire(resource storage.LockResource, operation Operation, operationID string) (*Handle, error) {
	return l.acquire(l.waitContext, resource, operation, operationID)
}

// AcquireContext 与 Acquire 相同，但用显式 ctx 取消等待（覆盖 Options.WaitContext）。
//
// 需要把某一次调用的取消和命令 ctx 分开的调用方用它（personal feedback 的 Submit 即如此）。
func (l *Locker) AcquireContext(
	ctx context.Context,
	resource storage.LockResource,
	operation Operation,
	operationID string,
) (*Handle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return l.acquire(ctx, resource, operation, operationID)
}

// acquire 是 Acquire 与 AcquireContext 的共同实现。
func (l *Locker) acquire(
	ctx context.Context,
	resource storage.LockResource,
	operation Operation,
	operationID string,
) (*Handle, error) {
	if err := resource.Validate(); err != nil {
		return nil, stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}
	if !operation.Valid() || !storage.IsUUIDv4(operationID) {
		return nil, stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}
	// 已经取消的命令不再尝试获取：即使预算为“不等待”，也必须报 CLI_COMMAND_CANCELLED，而不是让
	// 调用方把一次被取消的 mutation 误读成单纯的锁竞争。
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, cancelledWaitError(resource, operation, ctxErr, 0)
	}

	pid := l.ownerPID()
	if pid <= 0 {
		return nil, identityUnavailableError(resource, operation, "INVALID_PID")
	}
	observation := l.observeOwner(ctx, pid)
	if ctx.Err() != nil {
		return nil, cancelledWaitError(resource, operation, ctx.Err(), 0)
	}
	if observation.Status != process.StatusLive {
		return nil, identityUnavailableError(resource, operation, unavailableReason(observation))
	}
	if parsed := process.ParseProcessStartID(observation.ProcessStartID); parsed.Status != process.TokenKnown {
		return nil, identityUnavailableError(resource, operation, string(parsed.Status))
	}

	if err := l.ensureLayout(resource); err != nil {
		return nil, stateIOError(resource, operation, storage.ReasonOf(err))
	}

	// 等待用真实时间推进：注入的 Clock 只决定 owner 时间戳与 10 秒宽限判定，不能用来测量等待，
	// 否则固定时钟会让 deadline 永不到期（或立即到期）。
	started := time.Now()
	wait := l.waitBudget >= 0
	var deadline time.Time
	if wait {
		deadline = started.Add(l.waitBudget)
	}
	gate, gateErr := l.acquireResourceGate(ctx, resource, deadline, wait)
	if gateErr != nil {
		return nil, l.gateFailure(resource, operation, gateErr, started)
	}

	delay := acquireRetryInitial
	for {
		handle, err := l.attemptAcquire(resource, operation, operationID, pid, observation)
		if err == nil {
			handle.gate = gate
			return handle, nil
		}
		// 只有 SESSION_LOCKED 值得重试：身份不可用、锁已丢失、artifact 上限与 IO 失败都必须立即
		// 上浮，用重试掩盖它们只会让 Agent 看不到真正原因。
		if !wait || !isRetryableLockError(err) || !time.Now().Before(deadline) {
			gate.release()
			return nil, withWaited(err, started, wait)
		}
		sleep := delay
		if remaining := time.Until(deadline); remaining < sleep {
			sleep = remaining
		}
		if sleepErr := sleepContext(ctx, sleep); sleepErr != nil {
			gate.release()
			return nil, cancelledWaitError(resource, operation, sleepErr, time.Since(started))
		}
		if delay < acquireRetryMax {
			delay *= 2
		}
	}
}

// attemptAcquire 做一次完整的获取尝试：发布 pending、竞争 canonical、发布 owner 并复核。
//
// 每次尝试都重新生成 ownerToken 与 owner 文档：重试之间上一次的 pending/canonical 可能已经按
// quarantine 协议清理过，复用同一 token 会让残留证据与本次尝试互相指认。
func (l *Locker) attemptAcquire(
	resource storage.LockResource,
	operation Operation,
	operationID string,
	pid int,
	observation process.Observation,
) (*Handle, error) {
	ownerToken, err := l.newToken()
	if err != nil || !storage.IsUUIDv4(ownerToken) {
		return nil, stateIOError(resource, operation, "TOKEN_UNAVAILABLE")
	}
	acquiredAt := l.clock.Now().UTC().Format(ownerTimestampLayout)
	if !isCanonicalTimestamp(acquiredAt) {
		return nil, stateIOError(resource, operation, "CLOCK_INVALID")
	}
	ownerValue := &owner{
		SchemaVersion:  ownerSchemaVersion,
		OwnerToken:     ownerToken,
		PID:            pid,
		ProcessStartID: observation.ProcessStartID,
		OperationID:    operationID,
		Operation:      operation,
		Resource:       resource,
		AcquiredAt:     acquiredAt,
	}
	ownerData, err := ownerValue.marshal()
	if err != nil {
		return nil, stateIOError(resource, operation, "OWNER_ENCODE_FAILED")
	}

	pendingPath, err := l.paths.LockArtifactPath(resource, ownerToken+".pending")
	if err != nil {
		return nil, stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}
	if err := storage.CreatePrivateDirectoryExclusive(pendingPath); err != nil {
		return nil, stateIOError(resource, operation, storage.ReasonOf(err))
	}
	pendingInfo, err := storage.AssertDirectory(pendingPath, "LOCK_PENDING_NOT_DIRECTORY")
	if err != nil {
		return nil, stateIOError(resource, operation, storage.ReasonOf(err))
	}
	if err := l.writeOwner(filepath.Join(pendingPath, storage.LockOwnerFileName()), ownerData); err != nil {
		// 只回收本次 token 专属的 pending；其他 artifact 不属于这次 acquisition。owner 写入失败仍可能
		// 已经落盘，因此允许“没有 owner 或本次 token”。
		_ = l.tentativeRemove(resource, operation, pendingPath, pendingInfo, noOwnerOrToken(ownerValue.OwnerToken))
		return nil, stateIOError(resource, operation, storage.ReasonOf(err))
	}

	handle, err := l.acquireCanonical(resource, operation, ownerValue, ownerData, pendingPath, pendingInfo)
	if err != nil {
		if info, statErr := storage.LstatIfPresent(pendingPath); statErr == nil && info != nil {
			// Abort 只删除仍由本 token 拥有的 pending，避免误删后来者。
			_ = l.tentativeRemove(resource, operation, pendingPath, pendingInfo, ownerTokenIs(ownerValue.OwnerToken))
		}
		return nil, err
	}
	return handle, nil
}

// isRetryableLockError 判断一次获取失败是否只是“资源正忙”。
func isRetryableLockError(err error) bool {
	classified := protocol.FromError(err)
	return classified != nil && classified.Code == CodeLocked
}

// ensureLayout 创建并校验 root/locks/.artifacts/<resource>/.gates 全部 owned 目录。
//
// 只创建本次 resource 真正需要的目录，不提前生成其他业务目录。闸门目录在拿闸门之前就必须存在，
// 否则 OpenFile 会因为父目录缺失而失败。
func (l *Locker) ensureLayout(resource storage.LockResource) error {
	if err := l.paths.EnsureRoot(); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(l.paths.LocksRoot()); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(l.paths.LockArtifactsRoot()); err != nil {
		return err
	}
	if gateFileLockSupported {
		if err := storage.EnsurePrivateChildDirectory(l.paths.LockGatesRoot()); err != nil {
			return err
		}
	}
	artifactDir, err := l.paths.LockArtifactDirectory(resource)
	if err != nil {
		return err
	}
	return storage.EnsurePrivateChildDirectory(artifactDir)
}

// acquireCanonical 在 pending 已发布后竞争 canonical 锁目录。
//
// 最多只允许一次 stale 回收重试：第二次碰撞必须显式失败，不能在有界循环里持续删除，否则失败会被
// 掩盖成活锁。发布 owner 之后若 pending 清理或所有权复核失败，会先按 dev/ino + ownerToken 回收本次
// canonical 目录再返回，不会把不完整的锁留给后来者。
func (l *Locker) acquireCanonical(
	resource storage.LockResource,
	operation Operation,
	ownerValue *owner,
	ownerData []byte,
	pendingPath string,
	pendingInfo os.FileInfo,
) (*Handle, error) {
	lockPath, err := l.paths.LockDirectory(resource)
	if err != nil {
		return nil, stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}
	ownerPath, err := l.paths.LockOwnerFile(resource)
	if err != nil {
		return nil, stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}

	if l.beforePublish != nil {
		if err := l.beforePublish(pendingPath); err != nil {
			return nil, stateIOError(resource, operation, storage.ReasonOf(err))
		}
	}
	// artifact precheck：自己刚发布的 pending 必须能被精确回读，否则说明 artifact 目录已被替换；
	// 其他 live/unknown/宽限内的 artifact 表示有别的 writer 正在获取，必须直接 busy。
	if err := l.inspectArtifacts(resource, operation, &ownPending{path: pendingPath, owner: ownerValue, info: pendingInfo}); err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		existing, err := storage.LstatIfPresent(lockPath)
		if err != nil {
			return nil, stateIOError(resource, operation, storage.ReasonOf(err))
		}
		if existing != nil {
			if err := l.reclaimIfStale(resource, operation, attempt == 0); err != nil {
				return nil, err
			}
			continue
		}
		if err := storage.CreatePrivateDirectoryExclusive(lockPath); err != nil {
			if !errors.Is(err, fs.ErrExist) {
				return nil, stateIOError(resource, operation, storage.ReasonOf(err))
			}
			if err := l.reclaimIfStale(resource, operation, attempt == 0); err != nil {
				return nil, err
			}
			continue
		}
		canonicalInfo, err := storage.AssertDirectory(lockPath, "LOCK_NOT_DIRECTORY")
		if err != nil {
			// 刚创建的目录立即不可校验：不猜测归属，也不递归删除，直接失败由 artifact 宽限兜住。
			return nil, stateIOError(resource, operation, storage.ReasonOf(err))
		}
		if l.beforeOwnerPublish != nil {
			if hookErr := l.beforeOwnerPublish(lockPath); hookErr != nil {
				_ = l.tentativeRemove(resource, operation, lockPath, canonicalInfo, noOwner)
				return nil, stateIOError(resource, operation, storage.ReasonOf(hookErr))
			}
		}
		// canonical owner 必须以 create-if-absent 发布，不能用“临时文件 + rename”按路径覆盖写：
		// 本次 mkdir 的目录可能在这中间被别人按 10 秒宽限回收并重建，rename 会把后来者的 owner 顶掉。
		// O_CREAT|O_EXCL 让目标已存在时直接失败，绝不覆盖；目录若已被回收，这次写入要么落到已经脱离
		// 路径的 inode，要么因目标已存在/父目录消失而失败，随后 effect fence 会拒绝进入临界区。
		if writeErr := storage.CreateLockOwnerExclusive(ownerPath, ownerData, syncLockFile, syncLockDirectory); writeErr != nil {
			current, statErr := storage.LstatIfPresent(lockPath)
			if statErr == nil && current != nil && os.SameFile(current, canonicalInfo) {
				// 目录仍是本次 mkdir 的那一个：这是本目录内的 I/O 失败。发布调用失败不代表 owner 一定没
				// 落盘（例如写入成功、目录 fsync 才失败），所以必须按“没有 owner 或本次 token”回收，
				// 否则调用方收到失败却把这把 canonical 锁留在原地。
				_ = l.tentativeRemove(resource, operation, lockPath, canonicalInfo,
					noOwnerOrToken(ownerValue.OwnerToken))
				return nil, stateIOError(resource, operation, storage.ReasonOf(writeErr))
			}
			// 目录已被回收/重建：不触碰当前 canonical（可能属于别人），直接报锁已丢失。
			return nil, lockLostError(resource, operation)
		}
		if l.afterOwnerPublish != nil {
			if hookErr := l.afterOwnerPublish(lockPath); hookErr != nil {
				_ = l.tentativeRemove(resource, operation, lockPath, canonicalInfo,
					ownerTokenIs(ownerValue.OwnerToken))
				return nil, stateIOError(resource, operation, storage.ReasonOf(hookErr))
			}
		}

		handle := &Handle{
			Resource:      resource,
			Operation:     operation,
			OperationID:   ownerValue.OperationID,
			OwnerToken:    ownerValue.OwnerToken,
			lockPath:      lockPath,
			directoryInfo: canonicalInfo,
		}
		if err := l.tentativeRemove(resource, operation, pendingPath, pendingInfo,
			ownerTokenIs(ownerValue.OwnerToken)); err != nil {
			_ = l.tentativeRemove(resource, operation, lockPath, canonicalInfo,
				ownerTokenIs(ownerValue.OwnerToken))
			return nil, err
		}
		if err := l.AssertOwned(handle); err != nil {
			_ = l.tentativeRemove(resource, operation, lockPath, canonicalInfo,
				ownerTokenIs(ownerValue.OwnerToken))
			return nil, err
		}
		// artifact postcheck：发布并按 ownerToken 回读成功后再看一次 artifact。若此时出现 live/unknown/
		// 宽限内的其他 writer 证据，必须把自己刚发布的 canonical 移入 quarantine 并以 busy 失败，不进入
		// 临界区。canonical owner 已是互斥权威，所以这里只是在竞争窗口内保守让位：同时起步的竞争者可能
		// 因此各自撤回并重试（活锁风险），这是 state-foundation.md §4 的发布顺序所要求的取舍，由调用方按 busy
		// 重试收敛。
		if err := l.inspectArtifacts(resource, operation, nil); err != nil {
			_ = l.tentativeRemove(resource, operation, lockPath, canonicalInfo,
				ownerTokenIs(ownerValue.OwnerToken))
			return nil, err
		}
		return handle, nil
	}
	return nil, lockedError(resource, operation, "STALE_RETRY_EXHAUSTED")
}

// AssertOwned 复核 handle 仍拥有 canonical 锁目录。
//
// 它是 effect 边界 fence：目录路径、dev/ino、owner token、operationId 与 operation 任一改变都视为锁
// 已丢失，调用方必须停止副作用。读目录/owner 的 IO 失败同样无法证明归属，因此 fence 一律返回
// SESSION_LOCK_LOST；需要区分“证据不匹配”和“IO 失败”的调用方（Release）用 checkOwned 拿到原始原因。
func (l *Locker) AssertOwned(handle *Handle) error {
	if _, owned := l.checkOwned(handle); !owned {
		return lockLostError(handle.Resource, handle.Operation)
	}
	return nil
}

// checkOwned 复核 handle 仍拥有 canonical 锁目录，并区分丢失原因。
//
// 返回 (reason, false) 表示不再拥有：路径/dev/ino/owner/operation 不符是 OWNER_MISMATCH；读取目录或
// owner 文件本身失败是 IO_FAILED。两者都必须让调用方停止副作用且都不允许删除锁，但报告不能折叠成
// 同一原因，否则“无法证明归属”会被误报成“别人拿走了锁”。目录缺失、被替换成符号链接或非目录属于
// 证据不匹配，不是 IO 失败。
func (l *Locker) checkOwned(handle *Handle) (ReleaseReason, bool) {
	ioFailure := func() (ReleaseReason, bool) { return ReleaseIOFailed, false }
	expectedPath, err := l.paths.LockDirectory(handle.Resource)
	if err != nil {
		return ioFailure()
	}
	// 反向校验锁目录名仍能解析回同一个 resource：路径与 owner wire schema 必须互相可推导。
	parsedPath, parsedOK := storage.ParseLockDirectoryName(filepath.Base(expectedPath))
	if !parsedOK || !parsedPath.Equal(handle.Resource) || expectedPath != handle.lockPath {
		return ReleaseOwnerMismatch, false
	}
	info, statErr := storage.AssertDirectory(expectedPath, "LOCK_NOT_DIRECTORY")
	if statErr != nil {
		var unsafeErr *storage.UnsafeEntryError
		if errors.Is(statErr, fs.ErrNotExist) || errors.As(statErr, &unsafeErr) {
			return ReleaseOwnerMismatch, false
		}
		return ioFailure()
	}
	if handle.directoryInfo == nil || !os.SameFile(info, handle.directoryInfo) {
		return ReleaseOwnerMismatch, false
	}
	ownerPath, ownerErr := l.paths.LockOwnerFile(handle.Resource)
	if ownerErr != nil {
		return ioFailure()
	}
	current, readErr := l.readOwnerAt(ownerPath, handle.Resource)
	if readErr != nil {
		return ioFailure()
	}
	if current == nil || current.OwnerToken != handle.OwnerToken ||
		current.OperationID != handle.OperationID || current.Operation != handle.Operation {
		return ReleaseOwnerMismatch, false
	}
	return "", true
}

// Release 释放一把自己持有的锁。
//
// 释放先复用 effect fence，再把 canonical 目录 rename 到 `<ownerToken>.quarantine`，回读确认 dev/ino
// 与 ownerToken 都还是自己的才删除；不匹配时还原并返回 OWNER_MISMATCH，绝不删除别人的锁。读取目录或
// owner 的 IO 失败返回 IO_FAILED（不移动 canonical，因为无法证明归属）。若还原失败，保留 quarantine
// 并返回 QUARANTINE_RESTORE_FAILED（附带 quarantine basename），调用方据此区分“证据不匹配”、
// “IO 失败”和“无法还原”，不能折叠成同一原因。
func (l *Locker) Release(handle *Handle) ReleaseResult {
	// 闸门必须在任何返回路径上释放，包括 owner 不匹配与 IO 失败：它只负责排队，与 canonical 证据
	// 无关，留着只会让本进程一直占住该资源的队列。
	defer handle.releaseGate()
	if reason, owned := l.checkOwned(handle); !owned {
		return ReleaseResult{Released: false, Reason: reason}
	}
	// quarantine 名使用 ownerToken：释放的是已被自己证据确认的 canonical 目录，
	// 用 ownerToken 命名能让残留的 fence 直接指回它的持有者。tentativeRemove 走独立随机 token，不会与
	// 这里重名；`<ownerToken>.pending` 在发布成功后已清理，后缀也不同。若同名前一份 quarantine 仍残留
	// （上一次释放失败且 canonical 未还原），RenameNoReplace 会拒绝覆盖并报 IO_FAILED，不会误删它。
	quarantine, err := l.paths.LockArtifactPath(handle.Resource, handle.OwnerToken+".quarantine")
	if err != nil {
		return ReleaseResult{Released: false, Reason: ReleaseIOFailed}
	}
	if err := storage.RenameNoReplace(handle.lockPath, quarantine); err != nil {
		return ReleaseResult{Released: false, Reason: ReleaseIOFailed}
	}
	if l.afterQuarantineMove != nil {
		if hookErr := l.afterQuarantineMove(quarantine); hookErr != nil {
			// 测试钩子失败按 IO 失败处理；quarantine 已脱离 canonical 路径，必须让调用方看见它。
			return ReleaseResult{Released: false, Reason: ReleaseIOFailed, Quarantine: filepath.Base(quarantine)}
		}
	}
	moved, err := storage.AssertDirectory(quarantine, "LOCK_QUARANTINE_NOT_DIRECTORY")
	if err != nil {
		return ReleaseResult{Released: false, Reason: ReleaseIOFailed, Quarantine: filepath.Base(quarantine)}
	}
	if handle.directoryInfo == nil || !os.SameFile(moved, handle.directoryInfo) {
		return l.restoreReleaseQuarantine(handle, quarantine, ReleaseOwnerMismatch)
	}
	movedOwner, err := l.readOwnerAt(filepath.Join(quarantine, storage.LockOwnerFileName()), handle.Resource)
	if err != nil {
		return l.restoreReleaseQuarantine(handle, quarantine, ReleaseIOFailed)
	}
	if movedOwner == nil || movedOwner.OwnerToken != handle.OwnerToken || movedOwner.OperationID != handle.OperationID {
		return l.restoreReleaseQuarantine(handle, quarantine, ReleaseOwnerMismatch)
	}
	if err := removeLockDirectory(quarantine); err != nil {
		return ReleaseResult{Released: false, Reason: ReleaseIOFailed, Quarantine: filepath.Base(quarantine)}
	}
	// canonical 目录已校验并删除，释放结果就已是事实；artifact 清理失败不应该把“已释放”误报成失败，
	// 残留 artifact 会由下一次获取的 pre-publish 扫描按 stale/宽限规则处理。
	_ = l.inspectArtifacts(handle.Resource, handle.Operation, nil)
	return ReleaseResult{Released: true}
}

// restoreReleaseQuarantine 尝试把 quarantine 还原到 canonical 路径。
//
// 还原失败时保留 quarantine 作为 fence，并用 QUARANTINE_RESTORE_FAILED 让调用方区分“还原失败”
// 与普通 owner 不匹配/IO 失败；成功还原则返回 fallback 对应的原始原因。
func (l *Locker) restoreReleaseQuarantine(handle *Handle, quarantine string, fallback ReleaseReason) ReleaseResult {
	if err := storage.RenameNoReplace(quarantine, handle.lockPath); err != nil {
		return ReleaseResult{
			Released:   false,
			Reason:     ReleaseQuarantineRestoreFailed,
			Quarantine: filepath.Base(quarantine),
		}
	}
	return ReleaseResult{Released: false, Reason: fallback}
}

// reclaimIfStale 判定 canonical 锁目录是否可回收，并在允许时安全回收。
//
// owner 格式合法时只按进程身份比较：missing/reused 才回收。unknown（含未来 scheme 与损坏的已知 token）
// 一律当作 live/busy，不因 mtime 变旧而回收。owner 缺失/损坏/未写完时按目录 mtime 给 10 秒宽限。
func (l *Locker) reclaimIfStale(resource storage.LockResource, operation Operation, allowReclaim bool) error {
	lockPath, err := l.paths.LockDirectory(resource)
	if err != nil {
		return stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}
	info, err := storage.LstatIfPresent(lockPath)
	if err != nil {
		return stateIOError(resource, operation, storage.ReasonOf(err))
	}
	if info == nil {
		return nil
	}
	if _, err := storage.AssertDirectory(lockPath, "LOCK_NOT_DIRECTORY"); err != nil {
		return stateIOError(resource, operation, storage.ReasonOf(err))
	}
	existing, err := l.readOwnerAt(filepath.Join(lockPath, storage.LockOwnerFileName()), resource)
	if err != nil {
		return stateIOError(resource, operation, storage.ReasonOf(err))
	}

	stale := false
	if existing == nil {
		stale = l.graceExpired(info)
	} else {
		stale = l.ownerIsStale(existing)
	}
	if !stale {
		return lockedError(resource, operation, "ACTIVE_OR_INCOMPLETE_OWNER")
	}
	if !allowReclaim {
		return lockedError(resource, operation, "STALE_RETRY_EXHAUSTED")
	}
	var expectedOwner ownerMatcher = noOwner
	if existing != nil {
		expectedOwner = ownerTokenIs(existing.OwnerToken)
	}
	return l.tentativeRemove(resource, operation, lockPath, info, expectedOwner)
}

// ownerIsStale 只把 missing/reused 当作 stale；unknown 保守视为仍被持有。
func (l *Locker) ownerIsStale(existing *owner) bool {
	var observation process.Observation
	if cached := l.cachedSelf(existing.PID); cached != nil {
		// 闸门内可能检查本次或同进程另一把锁的 artifact；不能为这些稳定的自身证据再调 ps。
		observation = cached.observation
	} else {
		observation = l.identity.Observe(existing.PID)
	}
	comparison := l.identity.Compare(existing.ProcessStartID, observation)
	return comparison.Status == process.ComparisonMissing || comparison.Status == process.ComparisonReused
}

// graceExpired 判断 incomplete/invalid owner 的宽限期是否已过。
func (l *Locker) graceExpired(info os.FileInfo) bool {
	return l.clock.Now().UTC().Sub(info.ModTime()) >= incompleteOwnerGrace
}

// ownPending 是本次获取自己发布的 pending 证据。
type ownPending struct {
	path  string
	owner *owner
	info  os.FileInfo
}

// inspectArtifacts 有界扫描当前 resource 的 artifact 集合。
//
// 自己的 pending 必须能被精确回读（路径、dev/ino、owner 全等），否则视为锁丢失；其他 artifact 只有
// 明确 stale 才回收，live 或 unknown 都返回 busy，而扫描中途被别人正常清理掉（ENOENT）则跳过。
// 条目数或命名不合约定时返回 SESSION_LOCK_ARTIFACT_LIMIT，避免无界枚举或猜测未知中间态。
func (l *Locker) inspectArtifacts(resource storage.LockResource, operation Operation, own *ownPending) error {
	dir, err := l.paths.LockArtifactDirectory(resource)
	if err != nil {
		return stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}
	// 有界枚举：最多读 maxArtifactEntries+1 条。超过上限即失败，避免对异常/恶意目录做无界扫描。
	directory, err := os.Open(dir)
	if err != nil {
		return stateIOError(resource, operation, storage.ReasonOf(err))
	}
	entries, readErr := directory.ReadDir(maxArtifactEntries + 1)
	closeErr := directory.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return stateIOError(resource, operation, storage.ReasonOf(readErr))
	}
	if closeErr != nil {
		return stateIOError(resource, operation, storage.ReasonOf(closeErr))
	}
	if len(entries) > maxArtifactEntries {
		return artifactLimitError(resource)
	}
	for _, entry := range entries {
		name := entry.Name()
		artifactPath := filepath.Join(dir, name)
		if !storage.IsLockArtifactName(name) {
			return artifactLimitError(resource)
		}
		if l.beforeArtifactInspect != nil {
			if hookErr := l.beforeArtifactInspect(artifactPath); hookErr != nil {
				return stateIOError(resource, operation, storage.ReasonOf(hookErr))
			}
		}
		if own != nil && artifactPath == own.path {
			// 自己的 pending 走严格分支：它消失就是锁丢失，绝不能按“别人的 artifact 已清理”放宽。
			if err := l.verifyOwnPending(resource, operation, artifactPath, own); err != nil {
				return err
			}
			continue
		}
		if _, err := l.reclaimForeignArtifact(resource, operation, artifactPath); err != nil {
			return err
		}
	}
	return nil
}

// verifyOwnPending 精确回读本次 acquisition 自己发布的 pending 证据。
//
// 路径、dev/ino 与 owner 任一不符都返回 SESSION_LOCK_LOST；这里的 ENOENT 同样不接受“别人清理了它”
// 的解释——那说明本次发布证据被别人移除，继续获取可能让两个 writer 同时进入临界区。
func (l *Locker) verifyOwnPending(
	resource storage.LockResource,
	operation Operation,
	artifactPath string,
	own *ownPending,
) error {
	info, statErr := storage.AssertDirectory(artifactPath, "LOCK_PENDING_NOT_DIRECTORY")
	if statErr != nil {
		return lockLostError(resource, operation)
	}
	storedOwner, readErr := l.readOwnerAt(filepath.Join(artifactPath, storage.LockOwnerFileName()), resource)
	if readErr != nil {
		return stateIOError(resource, operation, storage.ReasonOf(readErr))
	}
	if !os.SameFile(info, own.info) || !storedOwner.equal(own.owner) {
		return lockLostError(resource, operation)
	}
	return nil
}

// reclaimForeignArtifact 处理扫描到的“别人的”artifact：明确 stale 才回收。
//
// 返回 gone=true 表示该条目在 ReadDir 之后、回读之前被别人正常清理掉（ENOENT），调用方应跳过它：
// ReadDir 与随后的 lstat 之间没有任何同步，把这种 ENOENT 折叠成 SESSION_STATE_IO_FAILED 会让完全
// 正常的并发收尾随机变成失败（4 进程竞争下每 100 次获取出现 3–9 次）。选择“跳过”而不是“按 busy
// 重试”，是因为条目消失并不构成竞争证据：canonical 锁仍由后续 canonical 检查与 artifact postcheck
// 把关，报 busy 只会制造无谓的等待。其余失败保持原来的稳定错误语义。
func (l *Locker) reclaimForeignArtifact(
	resource storage.LockResource,
	operation Operation,
	artifactPath string,
) (bool, error) {
	info, statErr := storage.AssertDirectory(artifactPath, "LOCK_ARTIFACT_NOT_DIRECTORY")
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return true, nil
		}
		return false, stateIOError(resource, operation, storage.ReasonOf(statErr))
	}
	// readOwnerAt 已把“owner 缺失”折成 (nil, nil)，因此这里只剩真正的读取失败；owner 文件消失属于
	// “invalid owner”，交给下面按 mtime 宽限判定，不做额外放宽。
	storedOwner, readErr := l.readOwnerAt(filepath.Join(artifactPath, storage.LockOwnerFileName()), resource)
	if readErr != nil {
		return false, stateIOError(resource, operation, storage.ReasonOf(readErr))
	}
	stale := false
	if storedOwner != nil {
		stale = l.ownerIsStale(storedOwner)
	} else {
		stale = l.graceExpired(info)
	}
	if !stale {
		return false, lockedError(resource, operation, "ACTIVE_OR_INCOMPLETE_ARTIFACT")
	}
	var expectedOwner ownerMatcher = noOwner
	if storedOwner != nil {
		expectedOwner = ownerTokenIs(storedOwner.OwnerToken)
	}
	return l.quarantineRemove(resource, operation, artifactPath, info, expectedOwner)
}

// tentativeRemove 把候选目录移入随机 quarantine，回读确认身份后才删除。
//
// 见 quarantineRemove。这里所有调用方只关心“这个目录是否已经消失”，所以 source 在移动前已被别人
// 清理掉的情形按成功返回（目标状态已达成）；需要区分“消失”与真正的 IO 失败时直接用 quarantineRemove。
func (l *Locker) tentativeRemove(
	resource storage.LockResource,
	operation Operation,
	source string,
	expected os.FileInfo,
	expectedOwner ownerMatcher,
) error {
	_, err := l.quarantineRemove(resource, operation, source, expected, expectedOwner)
	return err
}

// quarantineRemove 把候选目录移入随机 quarantine，回读确认身份后才删除。
//
// 这是“绝不删除别人新建的锁”的核心：rename 是原子的，但竞争者的 rename 可能把后来者新建的目录移走，
// 所以必须在移动后用 dev/ino 与调用方给出的 owner matcher 校验，不一致就还原。
//
// 返回 gone=true 且 err=nil 表示 source 在移动之前就已不存在（别人正常清理掉了）：只有 artifact 扫描
// 可以把这种情形当作“已不存在”，其他调用方仍按 IO 失败处理。
func (l *Locker) quarantineRemove(
	resource storage.LockResource,
	operation Operation,
	source string,
	expected os.FileInfo,
	expectedOwner ownerMatcher,
) (bool, error) {
	quarantineToken, err := l.newToken()
	if err != nil || !storage.IsUUIDv4(quarantineToken) {
		return false, stateIOError(resource, operation, "TOKEN_UNAVAILABLE")
	}
	quarantine, err := l.paths.LockArtifactPath(resource, quarantineToken+".quarantine")
	if err != nil {
		return false, stateIOError(resource, operation, "LOCK_ARGUMENT_INVALID")
	}
	if err := storage.RenameNoReplace(source, quarantine); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		return false, stateIOError(resource, operation, storage.ReasonOf(err))
	}
	if l.afterQuarantineMove != nil {
		if hookErr := l.afterQuarantineMove(quarantine); hookErr != nil {
			return false, stateIOError(resource, operation, storage.ReasonOf(hookErr))
		}
	}
	moved, err := storage.AssertDirectory(quarantine, "LOCK_QUARANTINE_NOT_DIRECTORY")
	if err != nil {
		// 无法证实归属：保留随机 quarantine 作为 fence，绝不继续发布或删除。
		return false, stateIOError(resource, operation, storage.ReasonOf(err))
	}
	matches := expected != nil && os.SameFile(moved, expected)
	if matches {
		movedOwner, readErr := l.readOwnerAt(filepath.Join(quarantine, storage.LockOwnerFileName()), resource)
		// 回读失败或 matcher 不成立都表示“不能确认这是当初那份证据”：还原并 fail-visible。
		matches = readErr == nil && expectedOwner != nil && expectedOwner(movedOwner)
	}
	if !matches {
		// 移走的不是当初那份证据（通常是别人新建的锁）：尽力还原；还原失败就留下 quarantine fence，
		// 并单独标出 QUARANTINE_RESTORE_FAILED，便于调用方区分“证据不匹配”和“无法还原”。
		if restoreErr := storage.RenameNoReplace(quarantine, source); restoreErr != nil {
			return false, quarantineRestoreFailedError(resource, operation, filepath.Base(quarantine))
		}
		return false, lockLostError(resource, operation)
	}
	if err := removeLockDirectory(quarantine); err != nil {
		return false, stateIOError(resource, operation, storage.ReasonOf(err))
	}
	return false, nil
}

// readOwnerAt 读取并校验 owner 文件。
//
// 不存在或文档不符合精确 schema 时返回 (nil, nil)：调用方把它当作 invalid owner，只允许按 mtime
// 宽限回收。文件读取本身的失败（superwide 权限、符号链接、超限、I/O）原样返回，交给上层分类。
func (l *Locker) readOwnerAt(path string, resource storage.LockResource) (*owner, error) {
	data, err := storage.ReadPrivateFileLimited(path, maxOwnerBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	parsed, ok := parseOwner(data)
	if !ok || !parsed.Resource.Equal(resource) {
		return nil, nil
	}
	return parsed, nil
}

// unavailableReason 把非 live observation 折算成稳定的身份不可用原因。
func unavailableReason(observation process.Observation) string {
	if observation.Status == process.StatusUnknown {
		return string(observation.Reason)
	}
	return strings.ToUpper(string(observation.Status))
}
