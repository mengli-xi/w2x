// Package materialize 把 canonical Rules/Values 物化到 Whistle 的 w2x-owned managed lists，并按
// desired/materialized 组合收敛。
//
// 职责边界：
//   - 只有本包写 `w2x-session-managed` 与 `w2x-record-active-managed`：握手（proc）只做 capability
//     检查，不再写任何 list；
//   - 每次写入都先完成 desired 的本地 commit（HEAD 已 durable），再写 Whistle，read-back 逐字节相等
//     后才推进 materialized；
//   - drift 只报告不修复，唯一覆盖入口是显式 `session start --rebuild-rules`（running Session 的
//     `rules rebuild` 属于后续包）。
//
// 它不创建 Rule revision、不判断 Round lifecycle、不打印输出：那些属于 mutation 层与命令层。
package materialize

import (
	"context"
	"errors"

	"w2x/internal/config/managed"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
)

// 稳定错误码。
const (
	// CodeArtifactDrift 表示 w2x-owned managed list 与 canonical 期望不符，需要显式 rebuild。
	CodeArtifactDrift = "SESSION_ENV_ARTIFACT_DRIFT"
	// CodeEffectUnknown 表示 Whistle 写入/读回无法证明效果（不属于 drift，需要重试收敛）。
	CodeEffectUnknown = "RULE_EFFECT_UNKNOWN"
	// CodeCapabilityUnavailable 表示 Whistle 的优先级能力不满足 w2x 前提（backRulesFirst）。
	CodeCapabilityUnavailable = "WHISTLE_CAPABILITY_UNAVAILABLE"
	// CodeManagedRulesDirty 表示 running Session 的普通 mutation 发现 w2x-owned list 被外部改写。
	//
	// 它与 start 的 SESSION_ENV_ARTIFACT_DRIFT 是同一事实的两个入口：running Session 只能用显式
	// `rules rebuild` 覆盖，因此普通 mutation 只报告、不修复。
	CodeManagedRulesDirty = "MANAGED_RULES_DIRTY"
)

// 固定 artifact 名，进入 drift/effect 错误的 details。
const (
	artifactSessionList = "session-list"
	artifactRecordList  = "record-active-list"
)

// ManagedLists 是 managed list 的读写端口。
//
// 端口是显式参数（而不是构造期绑定）：一次 start 可能在多个 candidate 端口之间重试，每次 effect
// 都必须作用在“刚刚通过 preflight 的那个实例”上。生产实现包装 internal/whistle/control。
type ManagedLists interface {
	// Read 读取全部 named list 的正文、selected 位、顺序与优先级设置。
	Read(ctx context.Context, port int) (control.ManagedLists, error)
	// Write 写入指定 list 的完整正文并设置 selected 位，返回写后的 read-back 快照。
	Write(ctx context.Context, port int, name, value string, selected bool) (control.ManagedLists, error)
	// MoveBefore 保证 name 排在 target 之前。
	MoveBefore(ctx context.Context, port int, name, target string) (control.ManagedLists, error)
}

// Deps 是物化器的外部依赖。
type Deps struct {
	// Store 是 canonical Rules/Values 权威源；必填。
	Store *store.Store
	// Lists 是 managed list 读写端口；nil 时用 Client 构造生产实现（controlLists）。
	Lists ManagedLists
	// Client 构造指定端口的 control 客户端；Lists 为 nil 时必填。
	Client func(port int) (*control.Client, error)
	// Clock 提供时间戳（仅用于为旧 Session 首次发布 HEAD）；默认系统时钟。
	Clock session.Clock
}

// Input 是一次物化的作用对象。
//
// Lock 是调用方已持有的 session mutation 锁：HEAD 发布前会在 rename 边界复核它，因此物化器自己
// 不获取锁，也不接受“没有锁”的写入。
type Input struct {
	// SessionID 是目标 Session。
	SessionID string
	// Port 是本轮 candidate 的 control 端口。
	Port int
	// OperationID 是本命令的 operation ID。
	OperationID string
	// Lock 是 session mutation 锁句柄。
	Lock *lock.Handle
}

// RebuildResult 是显式 rebuild 的结论。
//
// 它只公开检查数、修复数与 verified，不暴露 artifact 明细或正文。
type RebuildResult struct {
	// Changed 表示本次是否重写（或以 unknown 之外的方式推进）了 Rules artifact。
	Changed bool
	// CheckedCount 是检查过的 managed artifact 数量。
	CheckedCount int
	// RepairedCount 是被重写的 artifact 数量。
	RepairedCount int
}

// Port 是 Session lifecycle 需要的物化能力。
//
// create/lifecycle 通过这个窄端口使用物化器：测试可以注入 fake 覆盖“物化失败走回滚”的路径，而生产
// 装配必须使用 New 构造的真实实现。
type Port interface {
	// EnsureSessionInitialized 为新建 Session 发布初始 canonical 状态（不访问 Whistle）。
	EnsureSessionInitialized(ctx context.Context, sessionID, operationID, createdAt string, lock *lock.Handle, seeds ...store.InitialContent) error
	// Bootstrap 为新 Session 写入基线 + 冻结 RuleSet/Values 的渲染结果并读回验证。
	Bootstrap(ctx context.Context, input Input) error
	// ReconcileStart 按 desired/materialized 收敛 stopped→running 的 managed lists。
	ReconcileStart(ctx context.Context, input Input) error
	// Rebuild 用 local canonical revision 覆盖 drift 的 artifact。
	Rebuild(ctx context.Context, input Input) (RebuildResult, error)
}

// Materializer 是 Port 的生产实现。
type Materializer struct {
	deps Deps
}

// New 校验并补齐依赖。
func New(deps Deps) (*Materializer, error) {
	if deps.Store == nil {
		return nil, errors.New("config materialize: store is required")
	}
	if deps.Lists == nil {
		if deps.Client == nil {
			return nil, errors.New("config materialize: managed list port or control client factory is required")
		}
		deps.Lists = controlLists{client: deps.Client}
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	return &Materializer{deps: deps}, nil
}

// controlLists 是 ManagedLists 的生产实现。
type controlLists struct {
	client func(port int) (*control.Client, error)
}

// Read 见 ManagedLists。
func (c controlLists) Read(ctx context.Context, port int) (control.ManagedLists, error) {
	client, err := c.port(port)
	if err != nil {
		return control.ManagedLists{}, err
	}
	lists, failure := client.ReadManagedLists(ctx)
	if failure != nil {
		return control.ManagedLists{}, &listFailure{reason: failure.Reason}
	}
	return lists, nil
}

// Write 见 ManagedLists。
func (c controlLists) Write(
	ctx context.Context, port int, name, value string, selected bool,
) (control.ManagedLists, error) {
	client, err := c.port(port)
	if err != nil {
		return control.ManagedLists{}, err
	}
	lists, failure := client.WriteManagedList(ctx, name, value, selected)
	if failure != nil {
		return control.ManagedLists{}, &listFailure{reason: failure.Reason}
	}
	return lists, nil
}

// MoveBefore 见 ManagedLists。
func (c controlLists) MoveBefore(ctx context.Context, port int, name, target string) (control.ManagedLists, error) {
	client, err := c.port(port)
	if err != nil {
		return control.ManagedLists{}, err
	}
	lists, failure := client.MoveManagedListBefore(ctx, name, target)
	if failure != nil {
		return control.ManagedLists{}, &listFailure{reason: failure.Reason}
	}
	return lists, nil
}

// port 构造指定端口的 control 客户端。
func (c controlLists) port(port int) (*control.Client, error) {
	if port <= 0 {
		return nil, errors.New("config materialize: port is required")
	}
	return c.client(port)
}

// listFailure 把 control 的 typed failure 折算成错误，供上层映射成 RULE_EFFECT_UNKNOWN。
type listFailure struct {
	reason string
}

// Error 返回稳定说明。
func (f *listFailure) Error() string {
	return "config materialize: managed list operation failed (" + f.reason + ")"
}

// Reason 返回稳定 reason code。
func (f *listFailure) Reason() string { return f.reason }

// EnsureSessionInitialized 发布初始 revision 0、Value 快照与 HEAD，可含已预检的 profile 注入内容。
func (m *Materializer) EnsureSessionInitialized(
	_ context.Context,
	sessionID, operationID, createdAt string,
	lockHandle *lock.Handle,
	seeds ...store.InitialContent,
) error {
	return m.deps.Store.EnsureSessionInitialized(sessionID, operationID, createdAt, lockHandle, seeds...)
}

// Bootstrap 为新 Session 写入 HTTPS 基线与冻结 RuleSet/Values 的渲染结果。
//
// 顺序固定：读取 desired 的渲染 → 必要时写 Session list → 确保 Record list 为空且未选中 →
// 推进 materialized = desired。desired 在 `session new` 的候选启动之前就已 durable，因此这里的第一次
// Whistle 写入不会发生在“HEAD 还没落盘”的窗口里。
func (m *Materializer) Bootstrap(ctx context.Context, input Input) error {
	desired, err := m.requireCurrent(input.SessionID)
	if err != nil {
		return err
	}
	expected, err := managed.RenderSessionBody(desired.Desired.Rules, desired.Desired.Values)
	if err != nil {
		return err
	}
	lists, err := m.read(ctx, input)
	if err != nil {
		return err
	}
	if !matchesSession(lists, expected) {
		if err := m.writeSession(ctx, input, expected); err != nil {
			return err
		}
	}
	if !matchesIdleRecord(lists) {
		if err := m.writeRecordIdle(ctx, input); err != nil {
			return err
		}
	}
	head := desired.Head
	head.RecordCleanupPending = false
	head.Materialized = &head.Desired
	return m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock)
}

// ReconcileStart 收敛 stopped→running 的 managed lists。
//
// 只接受三种可证明的正文：旧 materialized 的渲染（known pending，直接覆盖为 latest desired）、desired
// 自身的渲染（只推进 materialized）与检查点 1 旧 Session 的 HTTPS 基线。其他正文、缺失 list 或
// selection 不一致都是 external drift，必须由 `session start --rebuild-rules` 显式授权。
func (m *Materializer) ReconcileStart(ctx context.Context, input Input) error {
	current, err := m.deps.Store.ReadSessionCurrent(input.SessionID)
	if err != nil {
		return err
	}
	lists, err := m.read(ctx, input)
	if err != nil {
		return err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return err
	}
	if !current.HasHead {
		// 检查点 1 的 Session 没有 Rule HEAD：只校验正文恰好是 HTTPS intercept 基线，不写 HEAD。
		// 第一次实际配置修改才会创建 revision/HEAD。
		if !matchesSession(lists, control.HTTPSInterceptBaseline) || !matchesIdleRecord(lists) {
			return driftError(input.SessionID, artifactSessionList)
		}
		return verifyOrder(lists, input.SessionID)
	}
	if current.Head.RecordCleanupPending {
		// abort/kill 在旧 Whistle 明确 gone 时留下的收尾义务：先清空并 unselect Record list，
		// read-back 通过后才删除 marker。Session list 保持原样。
		if !matchesIdleRecord(lists) {
			if err := m.writeRecordIdle(ctx, input); err != nil {
				return err
			}
		}
		head := current.Head
		head.RecordCleanupPending = false
		if err := m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock); err != nil {
			return err
		}
		current, err = m.requireCurrent(input.SessionID)
		if err != nil {
			return err
		}
		// Record list 刚刚被改写：后续判断必须基于新的 read-back，不能继续用清理前的快照。
		lists, err = m.read(ctx, input)
		if err != nil {
			return err
		}
		if err := verifyCapability(lists, input.SessionID); err != nil {
			return err
		}
	}
	if !matchesIdleRecord(lists) {
		return driftError(input.SessionID, artifactRecordList)
	}
	// 顺序校验放在 Record list 已确认为 idle 之后：Record list 的清理义务优先于顺序判定，而空/未选中
	// 的 Record list 不参与规则解析（见 orderNeedsRecordFirst）。
	if err := verifyOrder(lists, input.SessionID); err != nil {
		return err
	}
	expected, err := managed.RenderSessionBody(current.Desired.Rules, current.Desired.Values)
	if err != nil {
		return err
	}
	if current.Head.Materialized != nil && current.Head.Desired.Equal(*current.Head.Materialized) {
		if !matchesSession(lists, expected) {
			return driftError(input.SessionID, artifactSessionList)
		}
		if len(current.Head.ValueCleanupPending) > 0 {
			// 组合已经相等，只剩上次崩溃留下的退休义务：重发 HEAD 让 store 继续精确清理。
			head := current.Head
			return m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock)
		}
		return nil
	}
	if matchesSession(lists, expected) {
		// actual 已经是 latest desired：只推进 materialized，不重复写 Whistle。
		head := current.Head
		head.Materialized = &head.Desired
		return m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock)
	}
	if current.Materialized != nil {
		previous, renderErr := managed.RenderSessionBody(current.Materialized.Rules, current.Materialized.Values)
		if renderErr != nil {
			return renderErr
		}
		if matchesSession(lists, previous) {
			if err := m.writeSession(ctx, input, expected); err != nil {
				return err
			}
			head := current.Head
			head.Materialized = &head.Desired
			return m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock)
		}
	}
	return driftError(input.SessionID, artifactSessionList)
}

// ReconcileRunningMutation 是 running Session 普通 mutation 的前置收敛。
//
// 两个责任按固定顺序执行：
//  1. 已知 pending（desired != materialized）按 canonical desired 幂等覆盖并 read-back，推进 materialized；
//  2. 没有 pending 时校验 actual 与 render(desired) 逐字节一致。不一致属于 external drift，返回
//     MANAGED_RULES_DIRTY 且不写 Whistle——唯一覆盖入口是显式 `rules rebuild`。
//
// 它不修改 canonical revision、不创建内容，也不接受 non-idle 的 Record active list：本版本还没有
// Round，该 list 必须保持 empty + unselected。
func (m *Materializer) ReconcileRunningMutation(ctx context.Context, input Input) error {
	current, err := m.deps.Store.ReadSessionCurrent(input.SessionID)
	if err != nil {
		return err
	}
	lists, err := m.read(ctx, input)
	if err != nil {
		return err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return err
	}
	if !current.HasHead {
		// 检查点 1 的 running Session 没有 HEAD：只要正文仍是 HTTPS 基线，第一次 mutation 会通过
		// store 的“旧 Session 首次修改”路径发布 HEAD。
		if !matchesSession(lists, control.HTTPSInterceptBaseline) {
			return dirtyError(input.SessionID, artifactSessionList)
		}
		if !matchesIdleRecord(lists) {
			return dirtyError(input.SessionID, artifactRecordList)
		}
		return verifyOrderAsDirty(lists, input.SessionID)
	}
	if current.Head.RecordCleanupPending {
		// offline abort/kill 留下的清空义务：running 时先补完，再继续普通 mutation。
		if !matchesIdleRecord(lists) {
			if err := m.writeRecordIdle(ctx, input); err != nil {
				return err
			}
		}
		head := current.Head
		head.RecordCleanupPending = false
		if err := m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock); err != nil {
			return err
		}
		current, err = m.requireCurrent(input.SessionID)
		if err != nil {
			return err
		}
		lists, err = m.read(ctx, input)
		if err != nil {
			return err
		}
		if err := verifyCapability(lists, input.SessionID); err != nil {
			return err
		}
	}
	if !matchesIdleRecord(lists) {
		return dirtyError(input.SessionID, artifactRecordList)
	}
	if err := verifyOrderAsDirty(lists, input.SessionID); err != nil {
		return err
	}
	expected, err := managed.RenderSessionBody(current.Desired.Rules, current.Desired.Values)
	if err != nil {
		return err
	}
	if current.Head.Materialized != nil && current.Head.Desired.Equal(*current.Head.Materialized) {
		if !matchesSession(lists, expected) {
			return dirtyError(input.SessionID, artifactSessionList)
		}
		if len(current.Head.ValueCleanupPending) > 0 {
			// 组合已相等，只剩上次崩溃留下的退休义务：重发 HEAD 让 store 继续精确清理。
			head := current.Head
			return m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock)
		}
		return nil
	}
	// 已知 pending：直接按 canonical desired 覆盖，read-back 通过后才推进 materialized。
	if err := m.writeSession(ctx, input, expected); err != nil {
		return err
	}
	head := current.Head
	head.Materialized = &head.Desired
	return m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock)
}

// MaterializeSessionDesired 把已经 durable 的 desired 组合写入 Session list 并推进 materialized。
//
// 调用方必须已经在本地 commit 了新 revision（HEAD.desired 已推进），因此这里不做 drift 判定：
// pending materialization 是“必须覆盖”的授权，唯一要证明的是写入后 read-back 完全一致。
func (m *Materializer) MaterializeSessionDesired(ctx context.Context, input Input) error {
	current, err := m.requireCurrent(input.SessionID)
	if err != nil {
		return err
	}
	expected, err := managed.RenderSessionBody(current.Desired.Rules, current.Desired.Values)
	if err != nil {
		return err
	}
	lists, err := m.read(ctx, input)
	if err != nil {
		return err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return err
	}
	if current.Head.Materialized != nil && current.Head.Desired.Equal(*current.Head.Materialized) {
		// 组合已经相等（上一次 attempt 已收敛）：只复核正文，不重复写 Whistle。
		if !matchesSession(lists, expected) {
			return effectUnknown(input.SessionID, "READ_BACK_UNVERIFIED")
		}
		return nil
	}
	if err := m.writeSession(ctx, input, expected); err != nil {
		return err
	}
	head := current.Head
	head.Materialized = &head.Desired
	return m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock)
}

// Rebuild 用 local canonical revision 覆盖 drift 的 artifact。
//
// 全部 artifact 正确时不写 Whistle、不写 HEAD（除非只剩退休义务或 pending 组合需要推进 materialized）；
// 存在 drift 时只重写 drift 项。它不修改 canonical revision，也不触碰 Default、未知 named list 或
// Whistle 全局 Values。
func (m *Materializer) Rebuild(ctx context.Context, input Input) (RebuildResult, error) {
	current, err := m.deps.Store.ReadSessionCurrent(input.SessionID)
	if err != nil {
		return RebuildResult{}, err
	}
	if !current.HasHead {
		// 旧 Session 的显式 rebuild 是“第一次修改”：先发布 revision 0/HEAD，再按正常路径覆盖正文。
		if err := m.deps.Store.EnsureSessionInitialized(input.SessionID, input.OperationID,
			session.FormatTimestamp(m.deps.Clock.Now()), input.Lock); err != nil {
			return RebuildResult{}, err
		}
		current, err = m.requireCurrent(input.SessionID)
		if err != nil {
			return RebuildResult{}, err
		}
	}
	expected, err := managed.RenderSessionBody(current.Desired.Rules, current.Desired.Values)
	if err != nil {
		return RebuildResult{}, err
	}
	lists, err := m.read(ctx, input)
	if err != nil {
		return RebuildResult{}, err
	}
	if err := verifyCapability(lists, input.SessionID); err != nil {
		return RebuildResult{}, err
	}
	checked := 2
	repaired := 0
	if !matchesSession(lists, expected) {
		// 首次 Whistle effect 之前先发布 pending：这样 ack/取消都不会被记成“已验证”。
		if current.Head.Materialized != nil {
			pending := current.Head
			pending.Materialized = nil
			if err := m.deps.Store.PublishSessionHead(input.SessionID, pending, input.Lock); err != nil {
				return RebuildResult{}, err
			}
		}
		if err := m.writeSession(ctx, input, expected); err != nil {
			return RebuildResult{}, err
		}
		head := current.Head
		head.Materialized = &head.Desired
		if err := m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock); err != nil {
			return RebuildResult{}, err
		}
		repaired++
	} else if !current.Head.Desired.Equal(materializedRevision(current.Head)) ||
		len(current.Head.ValueCleanupPending) > 0 {
		head := current.Head
		head.Materialized = &head.Desired
		if err := m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock); err != nil {
			return RebuildResult{}, err
		}
	}
	if !matchesIdleRecord(lists) {
		if err := m.writeRecordIdle(ctx, input); err != nil {
			return RebuildResult{}, err
		}
		repaired++
	}
	if current.Head.RecordCleanupPending {
		latest, err := m.requireCurrent(input.SessionID)
		if err != nil {
			return RebuildResult{}, err
		}
		head := latest.Head
		head.RecordCleanupPending = false
		if err := m.deps.Store.PublishSessionHead(input.SessionID, head, input.Lock); err != nil {
			return RebuildResult{}, err
		}
	}
	// 重写之后重新读一次，确认顺序符合“Record 局部高于 Session 基线”（R21）。只有 Record list 真的
	// 参与解析时才需要调整；空/未选中的 Record list 不影响优先级。
	after, err := m.read(ctx, input)
	if err != nil {
		return RebuildResult{}, err
	}
	if err := verifyCapability(after, input.SessionID); err != nil {
		return RebuildResult{}, err
	}
	if orderNeedsRecordFirst(after) {
		if err := m.moveRecordBeforeSession(ctx, input); err != nil {
			return RebuildResult{}, err
		}
		repaired++
	}
	if err := verifyOrder(after, input.SessionID); err != nil {
		return RebuildResult{}, err
	}
	return RebuildResult{Changed: repaired > 0, CheckedCount: checked, RepairedCount: repaired}, nil
}

// materializedRevision 返回 HEAD 的 materialized 组合（nil 视为 {0,0} 之外的空组合）。
func materializedRevision(head store.SessionHead) store.ContentRevision {
	if head.Materialized == nil {
		return store.ContentRevision{RulesRevision: -1, ValuesRevision: -1}
	}
	return *head.Materialized
}

// requireCurrent 读取 Session 当前组合，并要求 HEAD 存在。
func (m *Materializer) requireCurrent(sessionID string) (*store.SessionCurrent, error) {
	current, err := m.deps.Store.ReadSessionCurrent(sessionID)
	if err != nil {
		return nil, err
	}
	if !current.HasHead {
		return nil, canonicalStateMissing(sessionID)
	}
	return current, nil
}

// read 读取 managed lists。
func (m *Materializer) read(ctx context.Context, input Input) (control.ManagedLists, error) {
	lists, err := m.deps.Lists.Read(ctx, input.Port)
	if err != nil {
		return control.ManagedLists{}, effectUnknown(input.SessionID, effectReason(err))
	}
	return lists, nil
}

// writeSession 写入 Session managed list 并验证正文、selected 位与顺序。
func (m *Materializer) writeSession(ctx context.Context, input Input, expected string) error {
	if err := m.assertOwned(input); err != nil {
		return err
	}
	lists, err := m.deps.Lists.Write(ctx, input.Port, control.ManagedSessionListName, expected, true)
	if err != nil {
		return effectUnknown(input.SessionID, effectReason(err))
	}
	return verifyLists(lists, input.SessionID, expected, true)
}

// writeRecordIdle 清空并 unselect Record active list，再验证结果。
func (m *Materializer) writeRecordIdle(ctx context.Context, input Input) error {
	if err := m.assertOwned(input); err != nil {
		return err
	}
	lists, err := m.deps.Lists.Write(ctx, input.Port, control.ManagedRecordActiveListName, "", false)
	if err != nil {
		return effectUnknown(input.SessionID, effectReason(err))
	}
	if !matchesIdleRecord(lists) {
		return effectUnknown(input.SessionID, "RECORD_LIST_NOT_CLEARED")
	}
	return verifyOrder(lists, input.SessionID)
}

// moveRecordBeforeSession 把 Record list 移到 Session list 之前（R21 局部优先）。
func (m *Materializer) moveRecordBeforeSession(ctx context.Context, input Input) error {
	if err := m.assertOwned(input); err != nil {
		return err
	}
	lists, err := m.deps.Lists.MoveBefore(ctx, input.Port,
		control.ManagedRecordActiveListName, control.ManagedSessionListName)
	if err != nil {
		return effectUnknown(input.SessionID, effectReason(err))
	}
	if orderNeedsRecordFirst(lists) {
		return effectUnknown(input.SessionID, "MANAGED_LIST_ORDER_UNVERIFIED")
	}
	return nil
}

// assertOwned 在每次外部 effect 之前复核 session 锁。
//
// 锁丢失时不允许继续写 managed list：那会把本次 start 的正文写到另一个 writer 已经接管的实例上。
func (m *Materializer) assertOwned(input Input) error {
	if err := m.deps.Store.AssertSessionLock(input.Lock, input.SessionID); err != nil {
		return err
	}
	return nil
}

// effectReason 把端口错误折算成稳定 reason code。
func effectReason(err error) string {
	var failure *listFailure
	if errors.As(err, &failure) {
		return failure.Reason()
	}
	return "CONTROL_CLIENT_FAILED"
}

// verifyLists 断言写入后的完整事实：Session 正文、selected 位与顺序都要满足期望。
func verifyLists(lists control.ManagedLists, sessionID, expectedSession string, expectedSelected bool) error {
	state := lists.List(control.ManagedSessionListName)
	if state.Value != expectedSession || state.Selected != expectedSelected || !state.Present {
		return effectUnknown(sessionID, "READ_BACK_UNVERIFIED")
	}
	if err := verifyOrder(lists, sessionID); err != nil {
		return err
	}
	return nil
}

// matchesSession 判断 Session list 是否恰好是期望正文并处于 selected。
func matchesSession(lists control.ManagedLists, expected string) bool {
	state := lists.List(control.ManagedSessionListName)
	return state.Present && state.Value == expected && state.Selected
}

// matchesIdleRecord 判断 Record active list 是否为空且未选中。
func matchesIdleRecord(lists control.ManagedLists) bool {
	state := lists.List(control.ManagedRecordActiveListName)
	if !state.Present {
		return true
	}
	return state.Value == "" && !state.Selected
}

// verifyCapability 拒绝反转 list 优先级的 Whistle 设置。
//
// `backRulesFirst` 打开时前一条规则反而优先，w2x 无法用固定顺序表达“Record 局部高于 Session 基线”；
// ADR 0017 R21 要求视为 capability drift 直接失败，而不是适配反转后的顺序。
func verifyCapability(lists control.ManagedLists, sessionID string) error {
	if lists.BackRulesFirst {
		return protocol.NewError(protocol.CategoryOperational, CodeCapabilityUnavailable,
			"Whistle resolves rule lists in reverse order; w2x-managed rule priority cannot be expressed",
			protocol.Object{"sessionId": sessionID, "reasonCode": "BACK_RULES_FIRST_ENABLED"})
	}
	if !lists.AllowMultipleChoice {
		return protocol.NewError(protocol.CategoryOperational, CodeCapabilityUnavailable,
			"Whistle does not allow multiple selected rule lists; w2x-managed lists cannot stay effective",
			protocol.Object{"sessionId": sessionID, "reasonCode": "MULTIPLE_CHOICE_DISABLED"})
	}
	return nil
}

// verifyOrder 校验 Session list 的位置，以及“参与的 Record list 必须在它之前”。
func verifyOrder(lists control.ManagedLists, sessionID string) error {
	sessionIndex := lists.Index(control.ManagedSessionListName)
	if sessionIndex < 0 {
		return driftError(sessionID, artifactSessionList)
	}
	if orderNeedsRecordFirst(lists) {
		return driftError(sessionID, artifactRecordList)
	}
	return nil
}

// orderNeedsRecordFirst 判断当前顺序是否违反 R21。
//
// 只有 Record list 真的存在、被选中且非空时才参与规则解析；此时它必须排在 Session list 之前。
// 空或未选中的 Record list 不影响优先级，也不强制顺序。
func orderNeedsRecordFirst(lists control.ManagedLists) bool {
	record := lists.List(control.ManagedRecordActiveListName)
	if !record.Present || !record.Selected || record.Value == "" {
		return false
	}
	recordIndex := lists.Index(control.ManagedRecordActiveListName)
	sessionIndex := lists.Index(control.ManagedSessionListName)
	if recordIndex < 0 {
		return true
	}
	if sessionIndex < 0 {
		return false
	}
	return recordIndex > sessionIndex
}

// canonicalStateMissing 构造“canonical 状态不可用”错误。
func canonicalStateMissing(sessionID string) error {
	return protocol.NewError(protocol.CategoryOperational, store.CodeCanonicalStateInvalid,
		"Canonical Session Rules/Values state is unavailable or invalid",
		protocol.Object{"sessionId": sessionID})
}

// driftError 构造 managed artifact drift 错误。
//
// details 只返回 artifact 名与 sessionId：不返回正文、header 或其他敏感 payload。
func driftError(sessionID, artifact string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeArtifactDrift,
		"Managed Rules artifact differs from the canonical Session expectation",
		protocol.Object{
			"sessionId":        sessionID,
			"artifact":         artifact,
			"recoveryRequired": true,
		}).WithHints(protocol.Hint{
		Code:    "SESSION_START_REBUILD_RULES",
		Kind:    protocol.HintRecovery,
		Message: "Rebuild the w2x-managed Whistle rules from the local canonical state.",
		Command: protocol.HintCommandOrNil([]string{"session", "start", "--rebuild-rules"}, sessionID),
	})
}

// dirtyError 构造 running mutation 的 external drift 错误。
//
// details 与 start 的 drift 保持同一组稳定字段；hint 指向唯一授权入口 `rules rebuild`。
func dirtyError(sessionID, artifact string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeManagedRulesDirty,
		"Managed Rules artifact differs from the canonical Session expectation",
		protocol.Object{
			"sessionId":        sessionID,
			"artifact":         artifact,
			"recoveryRequired": true,
		}).WithHints(protocol.Hint{
		Code:    "RULES_REBUILD",
		Kind:    protocol.HintRecovery,
		Message: "Run `w2x rules rebuild` to rewrite the drifted w2x-managed Whistle rules.",
		Command: protocol.HintCommandOrNil([]string{"rules", "rebuild"}, ""),
	})
}

// verifyOrderAsDirty 把顺序不符折算成 running mutation 的 drift 错误。
func verifyOrderAsDirty(lists control.ManagedLists, sessionID string) error {
	if err := verifyOrder(lists, sessionID); err != nil {
		return dirtyError(sessionID, artifactRecordList)
	}
	return nil
}

// effectUnknown 构造“Whistle 效果无法证明”错误。
func effectUnknown(sessionID, reason string) error {
	return protocol.NewError(protocol.CategoryOperational, CodeEffectUnknown,
		"Managed Rules effect could not be verified by read-back",
		protocol.Object{
			"sessionId":        sessionID,
			"reasonCode":       reason,
			"recoveryRequired": true,
		})
}
