// Package definition 实现 `w2x rules`、`w2x values` 与 `w2x record` 定义类命令的用例层。
//
// 职责边界：
//   - 目标解析：这些命令没有 session positional selector，目标固定按 `W2X_SESSION` > 最近 workspace
//     attachment 解析（见 docs/rules-values-record.md §2）；
//   - mutation 串行化：一律取得该 Session 的 mutation 锁，不引入第二把规则锁；
//   - 本地 canonical commit：Rule revision / Value 快照 / Record 定义由 internal/config/store 发布；
//   - 运行态收敛：running Session 的 Session 作用域修改必须物化并 read-back，stopped Session 只推进
//     desired（离线修改，下次 start 收敛）；idle Record 只写 canonical，不访问 Whistle。
//
// 不负责：CLI 参数解析与输出装配（internal/commands/rules|values|record）、managed list 渲染
// （internal/config/managed）、Round 生命周期与 active Round 的 Record 物化（后续 Round 包）。
package definition

import (
	"context"
	"errors"

	"w2x/internal/config"
	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// Limits 是定义命令的内部容量上限。
//
// 它只补 Record 定义数量这一项：Rule/Value 的 domain limits 由 internal/config 统一提供，避免同一
// 上限在两处各写一份。
type Limits struct {
	// RecordsPerSession 是单个 Session 允许的 Record 定义数量上限（见 docs/rules-values-record.md §8，固定 256）。
	RecordsPerSession int
}

// DefaultLimits 返回生产默认上限。
func DefaultLimits() Limits { return Limits{RecordsPerSession: 256} }

// withDefaults 补齐零值。
func (l Limits) withDefaults() Limits {
	if l.RecordsPerSession <= 0 {
		l.RecordsPerSession = DefaultLimits().RecordsPerSession
	}
	return l
}

// States 是 Session durable state 的读写端口。
//
// Round 生命周期必须推进 Session 的 `activeRound` 指针（registering/active/completing/aborting →
// 清空），因此这里同时需要 revision CAS 写入。生产实现是 internal/session.Repository；测试注入内存
// 状态，因此本包不依赖具体仓库或磁盘布局。
type States interface {
	// ReadState 返回该 UUID 的 state；不存在返回 (nil, nil)。
	ReadState(sessionID string) (session.State, error)
	// CompareAndSwapState 以 revision 为唯一期望值写入新 state；磁盘 revision 不符时返回冲突。
	CompareAndSwapState(handle *lock.Handle, expectRevision int, next session.State) error
}

// Locks 是 Session mutation 锁端口（与 lifecycle/attach 共用同一实现）。
//
// 本包自己获取与释放锁：store 的 HEAD 发布与 materializer 的 Whistle effect 都要求调用方持有同一把锁。
type Locks interface {
	// Acquire 取得该 resource 的 mutation 锁；已有 owner 时立即失败，不等待。
	Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error)
	// AssertOwned 在 effect 边界复核锁仍属于本次调用。
	AssertOwned(handle *lock.Handle) error
	// Release 释放锁；失败时调用方只能降级成 warning。
	Release(handle *lock.Handle) lock.ReleaseResult
}

// Targets 是 ambient 目标解析与 attachment 事务观察端口。
//
// 这些命令没有 positional selector，所以 Resolve 不接受参数；显式 `--session` 不属于本命令面。
type Targets interface {
	// Resolve 按 W2X_SESSION > 最近 workspace attachment 解析目标；都没有时返回 SESSION_TARGET_REQUIRED。
	Resolve() (*session.Target, error)
	// Reconcile 收敛既有 pending attachment journal，返回是否真的收敛了。
	Reconcile(operationID string) (bool, error)
	// PendingInvolves 判断 pending journal 是否涉及该 Session。
	PendingInvolves(sessionID string) (bool, error)
}

// Runtime 是在线配置准入与 Round 生命周期共用的运行实例事实端口。
//
// 它只回答两个问题：running 实例现在是否健康；某个运行实例的 Whistle 进程是否被证明已经消失。
// 生产实现复用 `session start/stop` 的健康探测与身份判据（见 internal/session/lifecycle），因此同一
// 个实例在 `session status` 与 `record stop/abort` 里不会得到两种结论。
type Runtime interface {
	// EnsureHealthy 返回 nil 表示实例身份与核心能力可用；否则返回可直接返回给调用方的稳定错误。
	EnsureHealthy(ctx context.Context, sessionID string) error
	// ProvenGone 只在 birth identity 明确 missing/reused 且旧 nonce 不再被服务时返回 true。
	ProvenGone(ctx context.Context, run session.CurrentRun) (bool, error)
}

// Materializer 是 running Session 的 managed list 物化端口。
//
// 只有 `internal/config/materialize.Materializer` 的生产实现可以写 w2x-owned list；测试用 fake 记录
// 调用顺序与失败注入。
type Materializer interface {
	// ReconcileRunningMutation 收敛已知 pending 并校验 external drift（drift 只报告不修复）。
	ReconcileRunningMutation(ctx context.Context, input materialize.Input) error
	// MaterializeSessionDesired 把已 durable 的 desired 组合写入并 read-back 验证。
	MaterializeSessionDesired(ctx context.Context, input materialize.Input) error
	// Rebuild 用 local canonical revision 覆盖 drift 的 artifact。
	Rebuild(ctx context.Context, input materialize.Input) (materialize.RebuildResult, error)

	// PrepareRecordStart 在创建 Round 之前做只读预检并返回起始 revision 组合。
	PrepareRecordStart(ctx context.Context, input materialize.RecordInput) (materialize.RecordStartRevisions, error)
	// ResumeRecordStart 是 registering 指针已发布时继续同一轮的只读预检。
	//
	// 它接受“Record HEAD 的 fence 正是 resumeRoundID”与“fence 还没发布”，不允许别的 roundId。
	ResumeRecordStart(ctx context.Context, input materialize.RecordInput,
		resumeRoundID string) (materialize.RecordStartRevisions, error)
	// BeginRecordRound 物化 active Record list 并推进 materialized。
	BeginRecordRound(ctx context.Context, input materialize.RecordInput, roundID string) error
	// ReconcileRecordMutation 是 active Record 普通 mutation 的前置收敛（drift 只报告）。
	ReconcileRecordMutation(ctx context.Context, input materialize.RecordInput) error
	// MaterializeRecordDesired 把已 durable 的 Record desired 写入 active list 并 read-back。
	MaterializeRecordDesired(ctx context.Context, input materialize.RecordInput) error
	// ClearRecordActive 撤掉 active Record list 并把 Record HEAD 恢复为 idle。
	ClearRecordActive(ctx context.Context, input materialize.RecordInput) error
	// DeferRecordActiveCleanup 记录“下一次 session start 清理 Record list”的义务。
	DeferRecordActiveCleanup(ctx context.Context, input materialize.RecordInput) error
}

// Deps 是用例层的全部外部依赖。
//
// 必填：States、Locks、Store、Materializer、Targets。其余字段为零值时 New 补默认实现。
type Deps struct {
	// States 读取 Session durable state。
	States States
	// Locks 是 Session mutation 锁。
	Locks Locks
	// Store 是 canonical Rules/Values/Record 持久化入口。
	Store *store.Store
	// Materializer 收敛 running Session 的 managed list。
	Materializer Materializer
	// Runtime 提供 Round lifecycle 需要的运行实例事实。
	Runtime Runtime
	// Targets 解析 ambient 目标并观察 attachment 事务。
	Targets Targets
	// EnvLookup 读取 `W2X_SESSION`；默认不读任何环境变量（由 Targets 的生产实现使用）。
	EnvLookup session.EnvLookup
	// Clock 提供 canonical UTC 时间戳。
	Clock session.Clock
	// NewUUID 生成 operation ID。
	NewUUID func() (string, error)
	// Files 读取 apply 文件与 `--file` 输入。
	Files InputFiles
	// Limits 是 Record 定义数量上限。
	Limits Limits
}

// UseCase 是定义命令的唯一编排入口。
type UseCase struct {
	deps Deps
}

// New 校验必填依赖并补齐默认实现。
func New(deps Deps) (*UseCase, error) {
	if deps.States == nil {
		return nil, errors.New("config definition: session state reader is required")
	}
	if deps.Locks == nil {
		return nil, errors.New("config definition: session lock port is required")
	}
	if deps.Store == nil {
		return nil, errors.New("config definition: canonical config store is required")
	}
	if deps.Materializer == nil {
		return nil, errors.New("config definition: managed list materializer is required")
	}
	if deps.Runtime == nil {
		return nil, errors.New("config definition: session runtime probe is required")
	}
	if deps.Targets == nil {
		return nil, errors.New("config definition: ambient target resolver is required")
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	if deps.NewUUID == nil {
		deps.NewUUID = session.NewUUIDv4
	}
	if deps.Files == nil {
		deps.Files = OSFiles{}
	}
	deps.Limits = deps.Limits.withDefaults()
	return &UseCase{deps: deps}, nil
}

// mutation 是一次持锁 mutation 的上下文。
type mutation struct {
	// state 是取得锁之后重新读取的 durable state（锁前快照可能已经进入过渡态）。
	state session.State
	// sessionID 是目标 Session UUID。
	sessionID string
	// lock 是本次持有的 mutation 锁。
	lock *lock.Handle
	// operationID 是本次命令的操作 ID（revision 与锁 owner 共用）。
	operationID string
	// warnings 是 mutation 过程中产生的附加注解。
	warnings []protocol.Warning
}

// addWarning 追加一条 warning。
func (m *mutation) addWarning(warning protocol.Warning) { m.warnings = append(m.warnings, warning) }

// newUUID 生成 operation ID。
func (u *UseCase) newUUID() (string, error) {
	operationID, err := u.deps.NewUUID()
	if err != nil {
		return "", protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Operation ID could not be generated", nil)
	}
	return operationID, nil
}

// domainLimits 返回本包使用的 Rule/Value 容量上限。
//
// 生产装配让 store 与用例层共用同一份 config.DefaultLimits：候选正文预检与 store 的 canonical 校验
// 必须对“多大算超限”给出一致结论，否则会出现“store 接受但 Whistle 拒绝”的窗口。测试若需要不同上限，
// 必须同时注入 store 与用例层，不能只改一侧。
func domainLimits() config.Limits { return config.DefaultLimits() }

// now 返回 canonical UTC 时间戳。
func (u *UseCase) now() string { return session.FormatTimestamp(u.deps.Clock.Now()) }

// withMutation 在 Session mutation 锁内执行一次定义变更。
//
// 顺序固定：ambient 解析前收敛 attachment journal → 解析目标 → 取得锁 → 锁内重读 state → 执行动作 →
// 释放锁。锁释放失败只降级成 warning：变更本身已经提交，把结果改写成失败会让 Agent 重复执行。
func (u *UseCase) withMutation(
	ctx context.Context,
	operation lock.Operation,
	action func(ctx context.Context, current *mutation) error,
) ([]protocol.Warning, error) {
	operationID, err := u.newUUID()
	if err != nil {
		return nil, err
	}
	target, handle, recovered, err := u.resolveAndLock(operation, operationID)
	if err != nil {
		return nil, err
	}
	warnings := []protocol.Warning{}
	if recovered {
		warnings = append(warnings, attachmentRecoveredWarning())
	}
	sessionID := target.State.Identity().ID
	state, err := u.deps.States.ReadState(sessionID)
	if err != nil {
		u.releaseQuietly(handle)
		return nil, err
	}
	if state == nil {
		u.releaseQuietly(handle)
		return nil, sessionNotFoundError(sessionID)
	}
	current := &mutation{state: state, sessionID: sessionID, lock: handle, operationID: operationID}
	if err := action(ctx, current); err != nil {
		u.releaseQuietly(handle)
		return nil, err
	}
	warnings = append(warnings, current.warnings...)
	warnings = append(warnings, u.release(handle)...)
	return warnings, nil
}

// resolveAndLock 解析目标并取得 mutation 锁。返回值 recovered 表示收敛过 attachment 事务。
//
// 取得锁之后若发现 pending journal 涉及本 UUID，释放锁、reconcile 并重新解析（有界 3 次）：禁止
// `session lock → attachments lock` 的嵌套锁序。
func (u *UseCase) resolveAndLock(
	operation lock.Operation,
	operationID string,
) (*session.Target, *lock.Handle, bool, error) {
	recoveredAny := false
	recovered, err := u.deps.Targets.Reconcile(operationID)
	if err != nil {
		return nil, nil, false, err
	}
	recoveredAny = recoveredAny || recovered
	for attempt := 0; attempt < 3; attempt++ {
		target, err := u.deps.Targets.Resolve()
		if err != nil {
			return nil, nil, false, err
		}
		sessionID := target.State.Identity().ID
		handle, err := u.deps.Locks.Acquire(storage.SessionLockResource(sessionID), operation, operationID)
		if err != nil {
			return nil, nil, false, err
		}
		involved, err := u.deps.Targets.PendingInvolves(sessionID)
		if err != nil {
			u.releaseQuietly(handle)
			return nil, nil, false, err
		}
		if !involved {
			return target, handle, recoveredAny, nil
		}
		u.releaseQuietly(handle)
		recovered, err := u.deps.Targets.Reconcile(operationID)
		if err != nil {
			return nil, nil, false, err
		}
		recoveredAny = recoveredAny || recovered
	}
	return nil, nil, false, protocol.NewError(protocol.CategoryOperational, lock.CodeLocked,
		"A workspace attachment transaction kept involving this session; retry the command",
		protocol.Object{"reasonCode": "ATTACHMENT_TRANSACTION_BUSY"})
}

// release 释放锁并把失败折算成 warning。
func (u *UseCase) release(handle *lock.Handle) []protocol.Warning {
	result := u.deps.Locks.Release(handle)
	if result.Released {
		return nil
	}
	return []protocol.Warning{lockReleaseWarning(string(result.Reason))}
}

// releaseQuietly 在错误路径上释放锁：主错误优先，释放失败不再覆盖它。
func (u *UseCase) releaseQuietly(handle *lock.Handle) { _ = u.deps.Locks.Release(handle) }

// readTarget 解析只读目标（不 reconcile、不取锁）。
func (u *UseCase) readTarget() (session.State, error) {
	target, err := u.deps.Targets.Resolve()
	if err != nil {
		return nil, err
	}
	return target.State, nil
}

// readState 读取锁内最新 state。
func (u *UseCase) readState(sessionID string) (session.State, error) {
	state, err := u.deps.States.ReadState(sessionID)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, sessionNotFoundError(sessionID)
	}
	return state, nil
}

// admitSession 执行所有定义命令共用的 lifecycle 准入。
//
// stopped 与 running 都允许读写定义；running 还要求 `session new` 已经收尾。过渡态一律返回稳定
// 错误/code，让 Agent 知道该重试还是该走恢复入口。
func admitSession(state session.State) error {
	meta := state.Identity()
	switch typed := state.(type) {
	case *session.RunningState:
		if typed.CreationCommit != nil {
			return protocol.NewError(protocol.CategoryOperational, CodeSessionCreationCommitPending,
				"Initial session creation commit must be finalized first",
				protocol.Object{"sessionId": meta.ID})
		}
		return nil
	case *session.StoppedState:
		return nil
	case *session.CreatingState:
		return protocol.NewError(protocol.CategoryOperational, session.CodeCreationInProgress,
			"Initial session creation is still in progress", protocol.Object{"sessionId": meta.ID})
	case *session.RecoveringNewState:
		return protocol.NewError(protocol.CategoryOperational, CodeSessionNewRecoveryRequired,
			"Initial session creation requires recovery", protocol.Object{"sessionId": meta.ID})
	case *session.KillingState:
		return protocol.NewError(protocol.CategoryOperational, session.CodeKillInProgress,
			"Session kill is in progress", protocol.Object{"sessionId": meta.ID})
	default:
		return sessionLifecycleError(meta.ID, lifecycleStatus(state.Lifecycle()), "")
	}
}

// roundInProgress 判断 Session 是否有 open Round（任一 phase）。
//
// 所有 Round 守卫都只调用这一个函数；`activeRound` 的表示再变化时只改这里，否则 Round 期间的
// SESSION_RULES_LOCKED / SESSION_BUSY 保护会静默失效。
func roundInProgress(running session.RunningState) bool {
	return running.ActiveRound != nil
}

// activeRoundForRecord 返回该 Record 自己的 open Round 指针；其他 Record 的 Round 返回 nil。
//
// 用 name 比较而不是“有没有 Round”：一个 Record 的 active Round 不能让另一个 idle Record 的读取或
// 本地修改变成忙碌。
func activeRoundForRecord(state sessionState, recordName string) *session.ActiveRound {
	running, ok := state.(*session.RunningState)
	if !ok || running.ActiveRound == nil || running.ActiveRound.RecordName != recordName {
		return nil
	}
	return running.ActiveRound
}

// recordHasOpenRound 判断该 Record 是否有 open Round。
func recordHasOpenRound(running *session.RunningState, recordName string) bool {
	return running.ActiveRound != nil && running.ActiveRound.RecordName == recordName
}

// admitRulesScope 在 lifecycle 准入之后执行 Round 权限检查（ADR 0017 R24）。
//
// 规则固定为：
//   - active Round 期间 Session scope 一律 SESSION_RULES_LOCKED；
//   - 目标 Record 就是本轮 Record 时，只有 `active` phase 允许修改（并立即物化）；registering/
//     completing/aborting 都返回 SESSION_BUSY，因为此时“规则是否真的生效”还没有唯一答案；
//   - 其他 idle Record 不受本轮影响，照旧只写本地 canonical。
func admitRulesScope(state session.State, recordName string) error {
	running, ok := state.(*session.RunningState)
	if !ok || !roundInProgress(*running) {
		return nil
	}
	round := running.ActiveRound
	if recordName == "" {
		return sessionRulesLockedError(round.RecordName, round.RoundID)
	}
	if recordName != round.RecordName {
		return nil
	}
	if round.Phase != session.RoundPhaseActive {
		return activeRoundBusyError(recordName, "ROUND_NOT_MUTABLE")
	}
	return nil
}

// admitRebuild 检查 `rules rebuild` 的准入：只允许 running 且没有 active Round。
func admitRebuild(state session.State) error {
	meta := state.Identity()
	running, ok := state.(*session.RunningState)
	if !ok {
		return sessionNotRunningError(meta.ID, lifecycleStatus(state.Lifecycle()))
	}
	if running.CreationCommit != nil {
		return protocol.NewError(protocol.CategoryOperational, CodeSessionCreationCommitPending,
			"Initial session creation commit must be finalized first",
			protocol.Object{"sessionId": meta.ID})
	}
	if roundInProgress(*running) {
		return activeRoundBusyError("", "ACTIVE_ROUND_IN_PROGRESS")
	}
	return nil
}

// runningPort 返回 running Session 的 control 端口。
func runningPort(state session.State) (int, error) {
	running, ok := state.(*session.RunningState)
	if !ok {
		return 0, sessionLifecycleError(state.Identity().ID, lifecycleStatus(state.Lifecycle()), "")
	}
	port := running.CurrentRun.Proxy.Port
	if port <= 0 {
		return 0, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Running Session has no control port", protocol.Object{"sessionId": running.ID})
	}
	return port, nil
}

// materializeInput 组装一次物化输入。
func (m *mutation) materializeInput(port int) materialize.Input {
	return materialize.Input{
		SessionID:   m.sessionID,
		Port:        port,
		OperationID: m.operationID,
		Lock:        m.lock,
	}
}

// recordMaterializeInput 组装一次 Record active list 物化输入。
func (m *mutation) recordMaterializeInput(port int, recordName string) materialize.RecordInput {
	return materialize.RecordInput{
		Input:      m.materializeInput(port),
		RecordName: recordName,
	}
}

// nowAfter 返回不早于 previous 的 canonical 时间戳。
//
// state 迁移要求 updatedAt 不回退：注入时钟在测试里可能落后于已发布 revision，因此这里显式取较大值，
// 而不是让一次合法的 Round 收敛因为时间比较被拒绝。
func nowAfter(stamp, previous string) string {
	if stamp < previous {
		return previous
	}
	return stamp
}

// valueReference 返回公开的 scope-qualified Value reference。
func valueReference(recordName, valueName string) (string, error) {
	scope, err := valueScope(recordName)
	if err != nil {
		return "", err
	}
	return scope.Reference(valueName)
}

// valueScope 返回 Values domain 的 scope。
func valueScope(recordName string) (values.Scope, error) {
	if recordName == "" {
		return values.SessionScope(), nil
	}
	return values.RecordScope(recordName)
}
