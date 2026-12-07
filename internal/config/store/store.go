// Package store 持久化 Rules/Values 的 canonical 权威源：Session Rule HEAD、不可变 Rule revision、
// 每 scope 的 Value 快照，以及 Record 定义与其 Rule HEAD。
//
// 布局固定为 `sessions/<uuid>/rules/{head.json,revisions/<n>.json}`、
// `sessions/<uuid>/values/snapshots/<n>.json`，Record 使用同一形状但位于
// `sessions/<uuid>/records/<record-name>/` 之下。Whistle managed list 是运行时物化，不属于本包；
// 本包不访问 Whistle、不判断 drift、不推进 Round。
//
// 三条写入不变量：
//   - 只有 HEAD/current pointer 可变，并且必须 atomic rename；发布前复核 session 锁仍属于本次调用；
//   - 不可变 revision/snapshot 使用 create-if-absent，已存在时即使内容相同也拒绝覆盖（崩溃留下的
//     精确 orphan 由调用方按编号重读确认）；
//   - Value 快照只保留 desired 与 last materialized 两个 revision，退休义务先随新指针一起落盘
//     （`valueCleanupPending`），再逐项删除，最后清标记。
package store

import (
	"errors"

	"w2x/internal/config"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// SchemaVersion 是本版本写入的 Rule HEAD schema；不可变内容的版本各自演进。
//
// 从检查点 2 起只写 v2：检查点 1 的 Session 没有 Rule HEAD（按 {0,0} 虚拟组合处理），因此不存在
// 需要迁移的 v1 文件。读到其他版本一律 fail closed，不猜字段语义。
const SchemaVersion = 2

// 持久化读取的绝对上限。
//
// 这些上限只保护 reader：历史文件可能由更宽松的 limits 写入，因此读取不能套用当前 domain limits，
// 否则收紧配置后会把曾经合法的数据误报成损坏。写入侧仍按 config.Limits 校验当前 generation。
const (
	// MaxHeadBytes 是 Rule HEAD 文件上限（契约固定 64 KiB）。
	MaxHeadBytes = 64 * 1024
	// MaxRuleRevisionBytes 是单条 Rule revision 的读取上限。
	MaxRuleRevisionBytes = 32 * 1024 * 1024
	// MaxValueSnapshotBytes 是单个 Value 快照的读取上限。
	MaxValueSnapshotBytes = 32*1024*1024 + 1024
	// MaxRecordDefinitionBytes 是 record.json 的读取上限。
	MaxRecordDefinitionBytes = 64 * 1024
	// headReadAttempts 是“HEAD 引用的 Value 快照刚被合法退休”时允许的重读次数。
	headReadAttempts = 3
)

// LockAsserter 是“写前复核调用方仍持有对应锁”的窄端口。
//
// 它与 internal/session.Repository 使用同一形状（生产实现都是 internal/storage/lock.Locker）；
// 本包不自己获取或释放锁——锁序属于命令与 lifecycle 层。
type LockAsserter interface {
	// AssertOwned 在 handle 已不再拥有 canonical 锁目录时返回错误。
	AssertOwned(handle *lock.Handle) error
}

// Options 是仓库的依赖注入点。
type Options struct {
	// Paths 是 go-v1 状态布局；必填。
	Paths storage.Paths
	// Locks 是写前锁复核端口；必填，否则写入无法证明互斥。
	Locks LockAsserter
	// Limits 是当前 generation 的 domain 容量上限；零值时用生产默认。
	Limits config.Limits
}

// Store 是 Rules/Values/Record 定义的持久化入口。
//
// 它不缓存状态：每次调用都从磁盘读到一份完整快照，避免把“内存里的期望”当成 durable 事实。它也不
// 扫描 revision 目录：orphan 只按精确编号处理（见 AppendSessionRules/AppendSessionValues）。
type Store struct {
	paths  storage.Paths
	locks  LockAsserter
	limits config.Limits
	// beforeRecordIdentityRecheck 是测试注入点：在 Record 目录第二次 lstat 之前执行。
	//
	// 生产永远为 nil。RECORD_CHANGED 的定义就是“两次 lstat 之间目录项被替换”，不注入这个窗口就无法
	// 稳定复现那一次替换；测试用它把并发 remove/recreate 固定成确定性序列。
	beforeRecordIdentityRecheck func(sessionID, recordName string)
}

// New 构造仓库。
func New(options Options) (*Store, error) {
	if options.Paths.Root() == "" {
		return nil, errors.New("config store: storage paths are required")
	}
	if options.Locks == nil {
		return nil, errors.New("config store: lock asserter is required")
	}
	limits := options.Limits
	if limits == (config.Limits{}) {
		// 零值表示“没有注入”，此时用生产默认值。部分字段为零仍然非法：那通常说明装配代码漏填，
		// 不能因为“大部分字段都有值”就退化成某项无上限。
		limits = config.DefaultLimits()
	}
	resolved, err := config.Resolve(limits)
	if err != nil {
		return nil, err
	}
	limits = resolved
	return &Store{paths: options.Paths, locks: options.Locks, limits: limits}, nil
}

// ContentRevision 是 desired/materialized 的 `{rulesRevision, valuesRevision}` 组合。
//
// 两个 revision 各自单调递增，但只有组合相等才代表“没有 pending materialization”。
type ContentRevision struct {
	// RulesRevision 是 canonical RuleSet revision。
	RulesRevision int `json:"rulesRevision"`
	// ValuesRevision 是 canonical ValueSet 快照 revision。
	ValuesRevision int `json:"valuesRevision"`
}

// Equal 判断两个组合是否完全相同。
func (c ContentRevision) Equal(other ContentRevision) bool {
	return c.RulesRevision == other.RulesRevision && c.ValuesRevision == other.ValuesRevision
}

// SessionHead 是 Session Rule HEAD（唯一可变 pointer）。
//
// 它只保存 desired/last-verified-materialized 组合与两个清理义务标记，不复制 immutable 内容。
type SessionHead struct {
	// SchemaVersion 固定为 2。
	SchemaVersion int `json:"schemaVersion"`
	// Desired 是本地 commit 的最新组合。
	Desired ContentRevision `json:"desired"`
	// Materialized 是最后一次 read-back 验证通过的组合；nil 表示尚无 verified materialization。
	Materialized *ContentRevision `json:"materialized"`
	// RecordCleanupPending 表示旧 Whistle 明确 gone 时留下的“下次 start 清空 Record list”义务。
	RecordCleanupPending bool `json:"recordCleanupPending,omitempty"`
	// ValueCleanupPending 是已解除引用、仍待删除的 Value 快照编号。
	ValueCleanupPending []int `json:"valueCleanupPending,omitempty"`
}

// RecordActiveRound 是 Record HEAD 中 active Round 的物化 checkpoint。
//
// 本包只保存结构：Round 生命周期由后续包写入，`materialized` 为 nil 表示 Rule HEAD 已指向该 Round
// 但 runtime 物化尚未验证。
type RecordActiveRound struct {
	// RoundID 是 active Round 的 UUID。
	RoundID string `json:"roundId"`
	// Materialized 是该 Round 已验证的物化组合；nil 表示 pending。
	Materialized *ContentRevision `json:"materialized"`
}

// RecordHead 是 Record 自己的 Rule HEAD。
//
// `ActiveRound == nil` 表示该 Record idle：它不应物化到 Record active list。
type RecordHead struct {
	// SchemaVersion 固定为 2。
	SchemaVersion int `json:"schemaVersion"`
	// Desired 是 Record 当前 Rules+Values 组合。
	Desired ContentRevision `json:"desired"`
	// ActiveRound 是 active Round 的物化 checkpoint；idle 时为 null。
	ActiveRound *RecordActiveRound `json:"activeRound"`
	// ValueCleanupPending 是已解除引用、仍待删除的 Value 快照编号。
	ValueCleanupPending []int `json:"valueCleanupPending,omitempty"`
}

// Content 是一份 immutable 的 canonical Rules+Values 组合及其 revision。
//
// 它只用于读取结果：写入路径按 revision 编号逐项发布，不存在“整体替换内容”的入口。
type Content struct {
	// RulesRevision 是 Rules 内容对应的 revision。
	RulesRevision int
	// Rules 是 canonical RuleSet。
	Rules rules.Set
	// ValuesRevision 是 Values 内容对应的 snapshot revision。
	ValuesRevision int
	// Values 是 canonical ValueSet。
	Values values.Set
}

// EmptyContent 返回 revision {0,0} 的空组合。
//
// 它用于两种可证明的虚拟事实：检查点 1 的旧 Session 没有 Rule HEAD；以及 Record 尚未创建。
func EmptyContent() Content {
	return Content{
		Rules:  rules.Set{Rules: []rules.Rule{}},
		Values: values.Set{Values: []values.Value{}},
	}
}

// Revision 返回该内容的组合。
func (c Content) Revision() ContentRevision {
	return ContentRevision{RulesRevision: c.RulesRevision, ValuesRevision: c.ValuesRevision}
}

// RecordDefinition 是 `record.json` 的 canonical 内容。
//
// 它只保存定义与计数器：current/materialized rule revision 只存在于 Record Rule HEAD，不复制进来。
type RecordDefinition struct {
	// SchemaVersion 固定为 1。
	SchemaVersion int `json:"schemaVersion"`
	// SessionID 是所属 Session 的 UUID。
	SessionID string `json:"sessionId"`
	// Name 是 Record name（identity）。
	Name string `json:"name"`
	// CreatedAt 是创建时间。
	CreatedAt string `json:"createdAt"`
	// UpdatedAt 是最近一次定义变化时间。
	UpdatedAt string `json:"updatedAt"`
	// Revision 是定义 revision（counter 变化也推进）。
	Revision int `json:"revision"`
	// NextSequence 是下一个 Round sequence。
	NextSequence int `json:"nextSequence"`
	// RoundCount 是已创建 Round 数量。
	RoundCount int `json:"roundCount"`
	// LastRoundID 是最近一个 Round；RoundCount 为 0 时必须为 nil。
	LastRoundID *string `json:"lastRoundId"`
}

// assertSessionLock 复核调用方仍持有该 Session 的 mutation 锁。
//
// Session 与 Record scope 都由同一把 Session 锁串行化：Rules/Values 不引入第二把锁，也不接受
// “看起来像锁”的其他资源。
func (s *Store) assertSessionLock(handle *lock.Handle, sessionID string) error {
	expected := storage.SessionLockResource(sessionID)
	if handle == nil || !handle.Resource.Equal(expected) {
		return lockNotHeldError(expected, "HANDLE_INVALID")
	}
	if err := s.locks.AssertOwned(handle); err != nil {
		return err
	}
	return nil
}

// AssertSessionLock 复核 handle 仍是该 Session 的 mutation 锁 owner。
//
// 物化器在每次 Whistle effect 之前调用它：锁可能在一次长 start 中被回收，此时继续写 managed list 会
// 让两个 writer 的规则互相覆盖。
func (s *Store) AssertSessionLock(handle *lock.Handle, sessionID string) error {
	return s.assertSessionLock(handle, sessionID)
}

// validTimestamp 复用 session 的 canonical UTC 毫秒判据。
func validTimestamp(value string) bool { return session.ValidTimestamp(value) }
