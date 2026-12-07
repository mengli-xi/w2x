package store

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"sort"

	"w2x/internal/config"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// AppendResult 是一次本地 canonical mutation 的结果。
//
// Changed 为 false 时 Revision 是当前已发布的组合：调用方据此返回 `changed: false`，不得再写 Whistle
// 或推进 revision。
type AppendResult struct {
	// Revision 是 mutation 后的 desired 组合。
	Revision ContentRevision
	// Changed 表示是否真的产生了新 revision。
	Changed bool
}

// RevisionMeta 是一次 Rules mutation 的来源事实。
type RevisionMeta struct {
	// Operation 是来源操作。
	Operation RuleOperation
	// OperationID 是命令 operation ID（UUID v4）。
	OperationID string
	// CreatedAt 是 canonical UTC 时间戳。
	CreatedAt string
	// RoundID 只在 Operation 为 reset 时给出。
	RoundID string
	// ApplyMode 只在 Operation 为 apply 时给出。
	ApplyMode ApplyMode
	// RestoredFromRevision 只在 Operation 为 reset 时给出。
	RestoredFromRevision *int
}

// InitialContent 是新 Session 的冻结注入内容；不用于已有 Session 的修改。
type InitialContent struct {
	Rules  rules.Set
	Values values.Set
}

// EnsureSessionInitialized 为新建 Session 发布初始 canonical 状态。
//
// 顺序固定为“immutable revision 0 → Value 快照 0（可含注入项） → HEAD desired {0,0}/materialized null”：desired
// 组合必须在第一次 Whistle effect 之前 durable 落盘，否则物化器可能写出一个 HEAD 无法解释的正文。
// 已存在 HEAD 时它是 no-op（不重置已验证的 materialized）；HEAD 缺失但 revision 0 已存在（上次崩溃
// 留下的精确 orphan）时继续发布 HEAD。
func (s *Store) EnsureSessionInitialized(sessionID, operationID, createdAt string, handle *lock.Handle, seeds ...InitialContent) error {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return err
	}
	scope, err := SessionScope(sessionID)
	if err != nil {
		return err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return err
	}
	current, err := s.readCurrent(scope)
	if err != nil {
		return err
	}
	if current.HasHead {
		return nil
	}
	if err := s.ensureOwnerLayout(paths); err != nil {
		return err
	}
	seed := InitialContent{Rules: rules.Set{Rules: []rules.Rule{}}, Values: values.Set{Values: []values.Value{}}}
	if len(seeds) > 1 {
		return stateInvalidError("$", "INITIAL_CONTENT_INVALID")
	}
	if len(seeds) == 1 {
		seed = seeds[0]
	}
	var seedErr error
	seed.Rules, seedErr = rules.CheckLimits(seed.Rules)
	if seedErr != nil {
		return seedErr
	}
	seed.Values, seedErr = values.Canonicalize(seed.Values)
	if seedErr != nil {
		return seedErr
	}
	initial := ContentRevision{}
	if err := s.ensureRuleRevision(paths, RevisionInput{
		Revision:    initial.RulesRevision,
		Rules:       seed.Rules,
		Operation:   OperationInit,
		OperationID: operationID,
		CreatedAt:   createdAt,
	}, initial); err != nil {
		return err
	}
	if err := s.ensureValueSnapshot(paths, initial.ValuesRevision, seed.Values); err != nil {
		return err
	}
	return s.publishHead(scope, paths, current, headFacts{
		desired:      initial,
		materialized: nil,
	}, handle)
}

// CreateRuleRevision 以 create-if-absent 发布一条 immutable Rule revision。
//
// 目标已存在时返回冲突（即使内容相同）：覆盖历史会让“revision 编号唯一对应一份内容”失效。调用方
// 若需要容忍崩溃留下的精确 orphan，应使用 AppendSessionRules 的编号重读路径。
func (s *Store) CreateRuleRevision(scope Scope, input RevisionInput, handle *lock.Handle) (RuleRevision, error) {
	if err := s.assertSessionLock(handle, scope.SessionID()); err != nil {
		return RuleRevision{}, err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return RuleRevision{}, err
	}
	if err := s.ensureOwnerLayout(paths); err != nil {
		return RuleRevision{}, err
	}
	return s.createRuleRevision(paths, input)
}

// PublishSessionHead 原子替换 Session Rule HEAD。
//
// 它是唯一可变 pointer 的发布入口：先校验引用内容存在、desired 不回退、退休义务不指向仍在引用的
// 编号，再计算需要退休的 Value 快照；两者都通过后才写盘。
func (s *Store) PublishSessionHead(sessionID string, head SessionHead, handle *lock.Handle) error {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return err
	}
	scope, err := SessionScope(sessionID)
	if err != nil {
		return err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return err
	}
	normalized, err := normalizeSessionHead(head)
	if err != nil {
		return err
	}
	current, err := s.readCurrent(scope)
	if err != nil {
		return err
	}
	return s.publishHead(scope, paths, current, headFacts{
		desired:              normalized.Desired,
		materialized:         normalized.Materialized,
		recordCleanupPending: normalized.RecordCleanupPending,
		valueCleanupPending:  normalized.ValueCleanupPending,
	}, handle)
}

// PublishRecordHead 原子替换某个 Record 的 Rule HEAD。
//
// Record scope 与 Session scope 共用同一把 Session 锁；本方法不做 Round lifecycle 判定（那属于
// record 命令），只保证 HEAD 的 schema 与引用一致。
func (s *Store) PublishRecordHead(sessionID, recordName string, head RecordHead, handle *lock.Handle) error {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return err
	}
	scope, err := RecordScope(sessionID, recordName)
	if err != nil {
		return err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return err
	}
	normalized, err := normalizeRecordHead(head)
	if err != nil {
		return err
	}
	current, err := s.readCurrent(scope)
	if err != nil {
		return err
	}
	facts := headFacts{
		isRecord:            true,
		desired:             normalized.Desired,
		materialized:        recordMaterialized(normalized),
		valueCleanupPending: normalized.ValueCleanupPending,
	}
	if normalized.ActiveRound != nil {
		facts.activeRoundID = normalized.ActiveRound.RoundID
	}
	return s.publishHead(scope, paths, current, facts, handle)
}

// recordMaterialized 返回 Record HEAD 中 active Round 的物化组合。
func recordMaterialized(head RecordHead) *ContentRevision {
	if head.ActiveRound == nil {
		return nil
	}
	return head.ActiveRound.Materialized
}

// AppendSessionRules 内容幂等地发布一条新的 Session Rules revision，并推进 desired.rulesRevision。
//
// 它只写本地 canonical 权威源：不访问 Whistle、不推进 materialized。stopped Session 的连续离线修改
// 因此只推进 desired，由下一次 normal start 统一收敛。内容未变化时返回 changed=false 且不写 HEAD。
func (s *Store) AppendSessionRules(sessionID string, next rules.Set, meta RevisionMeta, handle *lock.Handle) (AppendResult, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return AppendResult{}, err
	}
	canonical, err := rules.CheckLimits(next, s.limits)
	if err != nil {
		return AppendResult{}, err
	}
	scope, err := SessionScope(sessionID)
	if err != nil {
		return AppendResult{}, err
	}
	current, err := s.ReadSessionCurrent(sessionID)
	if err != nil {
		return AppendResult{}, err
	}
	if !current.HasHead {
		// 检查点 1 的旧 Session 没有 HEAD：第一次实际修改才发布 revision 0/空快照/HEAD（ADR 0017 工程
		// 默认）。这一步必须在本函数内完成，否则新 revision 会引用不存在的 revision 0/快照 0。
		if err := s.EnsureSessionInitialized(sessionID, meta.OperationID, meta.CreatedAt, handle); err != nil {
			return AppendResult{}, err
		}
		current, err = s.ReadSessionCurrent(sessionID)
		if err != nil {
			return AppendResult{}, err
		}
	}
	if sameRules(canonical, current.Desired.Rules) {
		return AppendResult{Revision: current.Head.Desired, Changed: false}, nil
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.ensureOwnerLayout(paths); err != nil {
		return AppendResult{}, err
	}
	nextRevision := current.Head.Desired.RulesRevision + 1
	if _, err := s.createRuleRevision(paths, RevisionInput{
		Revision:             nextRevision,
		Rules:                canonical,
		Operation:            meta.Operation,
		OperationID:          meta.OperationID,
		CreatedAt:            meta.CreatedAt,
		RoundID:              meta.RoundID,
		ApplyMode:            meta.ApplyMode,
		RestoredFromRevision: meta.RestoredFromRevision,
	}); err != nil {
		if !isAlreadyExists(err) {
			return AppendResult{}, err
		}
		// 上一次 attempt 可能已经写下同一编号的 revision 但没来得及推进 HEAD：只有内容完全相同才能
		// 认定这是同一个 orphan，否则编号已经对应另一份内容，必须 fail closed。
		existing, readErr := s.readRuleRevision(paths, nextRevision)
		if readErr != nil {
			return AppendResult{}, readErr
		}
		if !sameRules(existing, canonical) {
			return AppendResult{}, stateInvalidError("$.revision", "REVISION_CONTENT_MISMATCH")
		}
	}
	desired := ContentRevision{RulesRevision: nextRevision, ValuesRevision: current.Head.Desired.ValuesRevision}
	snapshot, err := s.readCurrent(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.publishHead(scope, paths, snapshot, headFacts{
		desired:              desired,
		materialized:         current.Head.Materialized,
		recordCleanupPending: current.Head.RecordCleanupPending,
	}, handle); err != nil {
		return AppendResult{}, err
	}
	return AppendResult{Revision: desired, Changed: true}, nil
}

// AppendSessionValues 内容幂等地发布一份新的 ValueSet 快照，并推进 desired.valuesRevision。
//
// 与 AppendSessionRules 一样只写本地权威源。旧快照的退休义务由 HEAD 发布统一计算，因此这里不需要
// 调用方自己决定删哪个编号。
func (s *Store) AppendSessionValues(
	sessionID string,
	next values.Set,
	meta RevisionMeta,
	handle *lock.Handle,
) (AppendResult, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return AppendResult{}, err
	}
	canonical, err := canonicalValueSet(next, s.limits)
	if err != nil {
		return AppendResult{}, err
	}
	scope, err := SessionScope(sessionID)
	if err != nil {
		return AppendResult{}, err
	}
	current, err := s.ReadSessionCurrent(sessionID)
	if err != nil {
		return AppendResult{}, err
	}
	if !current.HasHead {
		// 与 Rules 相同：旧 Session 的第一次修改同时发布 revision 0、空快照与 HEAD。meta 提供
		// operation ID 与时间戳，避免用零值写出一份 schema 不合法的 revision。
		if err := s.EnsureSessionInitialized(sessionID, meta.OperationID, meta.CreatedAt, handle); err != nil {
			return AppendResult{}, err
		}
		current, err = s.ReadSessionCurrent(sessionID)
		if err != nil {
			return AppendResult{}, err
		}
	}
	if sameValues(canonical, current.Desired.Values) {
		return AppendResult{Revision: current.Head.Desired, Changed: false}, nil
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.ensureOwnerLayout(paths); err != nil {
		return AppendResult{}, err
	}
	nextRevision := current.Head.Desired.ValuesRevision + 1
	if err := s.createValueSnapshot(paths, nextRevision, canonical); err != nil {
		if !isAlreadyExists(err) {
			return AppendResult{}, err
		}
		existing, readErr := s.readValues(paths, nextRevision)
		if readErr != nil {
			return AppendResult{}, readErr
		}
		if !sameValues(existing, canonical) {
			return AppendResult{}, stateInvalidError("$.revision", "SNAPSHOT_CONTENT_MISMATCH")
		}
	}
	desired := ContentRevision{RulesRevision: current.Head.Desired.RulesRevision, ValuesRevision: nextRevision}
	snapshot, err := s.readCurrent(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.publishHead(scope, paths, snapshot, headFacts{
		desired:              desired,
		materialized:         current.Head.Materialized,
		recordCleanupPending: current.Head.RecordCleanupPending,
	}, handle); err != nil {
		return AppendResult{}, err
	}
	return AppendResult{Revision: desired, Changed: true}, nil
}

// CreateRecordDefinition 发布一个全新的 Record 子树（定义 + revision 0 + 快照 0 + idle HEAD）。
//
// 目录以 create-if-absent 认领，因此同名 Record 已存在时返回冲突。中途失败会尽力删除本次刚创建的
// 子树，避免留下半个 Record；最终“整棵子树原子可见”的发布方式属于 record 命令（staging + rename）。
func (s *Store) CreateRecordDefinition(
	sessionID, recordName, operationID, createdAt string,
	handle *lock.Handle,
) (*RecordDefinition, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return nil, err
	}
	if !validTimestamp(createdAt) {
		return nil, stateInvalidError("$.createdAt", "TIMESTAMP_INVALID")
	}
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	sessionDirectory, err := s.sessionDirectory(sessionID)
	if err != nil {
		return nil, err
	}
	if _, err := storage.AssertDirectory(sessionDirectory, "SESSION_DIRECTORY_MISSING"); err != nil {
		return nil, stateIOError("create-record", storage.ReasonOf(err))
	}
	recordsDirectory := layout.paths.ownerDirectory[:len(layout.paths.ownerDirectory)-len(recordName)-1]
	if err := storage.EnsurePrivateChildDirectory(recordsDirectory); err != nil {
		return nil, stateIOError("create-record", storage.ReasonOf(err))
	}
	// Record 目录本身是“同名 Record 是否已存在”的裁决点：先独占创建，再做其余写入。
	if err := storage.CreatePrivateDirectoryExclusive(layout.ownerDirectory); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, recordNameInUseError(recordName)
		}
		return nil, stateIOError("create-record", storage.ReasonOf(err))
	}
	definition := RecordDefinition{
		SchemaVersion: 1,
		SessionID:     sessionID,
		Name:          recordName,
		CreatedAt:     createdAt,
		UpdatedAt:     createdAt,
		Revision:      0,
		NextSequence:  1,
		RoundCount:    0,
		LastRoundID:   nil,
	}
	document, err := encodeRecordDefinition(definition)
	if err != nil {
		s.abandonRecordLayout(layout)
		return nil, err
	}
	if err := s.ensureRecordLayoutDirectories(layout.paths); err != nil {
		s.abandonRecordLayout(layout)
		return nil, err
	}
	initial := ContentRevision{}
	if _, err := s.createRuleRevision(layout.paths, RevisionInput{
		Revision:    initial.RulesRevision,
		Rules:       rules.Set{Rules: []rules.Rule{}},
		Operation:   OperationInit,
		OperationID: operationID,
		CreatedAt:   createdAt,
	}); err != nil {
		s.abandonRecordLayout(layout)
		return nil, err
	}
	if err := s.createValueSnapshot(layout.paths, initial.ValuesRevision, values.Set{Values: []values.Value{}}); err != nil {
		s.abandonRecordLayout(layout)
		return nil, err
	}
	if err := storage.CreatePrivateFileExclusive(layout.definitionPath, document); err != nil {
		s.abandonRecordLayout(layout)
		if errors.Is(err, fs.ErrExist) {
			return nil, recordNameInUseError(recordName)
		}
		return nil, stateIOError("create-record", storage.ReasonOf(err))
	}
	scope, err := RecordScope(sessionID, recordName)
	if err != nil {
		s.abandonRecordLayout(layout)
		return nil, err
	}
	if err := s.publishHead(scope, layout.paths, currentSnapshot{}, headFacts{
		isRecord: true,
		desired:  initial,
	}, handle); err != nil {
		s.abandonRecordLayout(layout)
		return nil, err
	}
	return &definition, nil
}

// abandonRecordLayout 删除本次刚创建但未完成发布的 Record 子树。
//
// 只对本次独占认领的目录调用，且只删除本包写入的固定内容；删除失败保留现场（下一次 create 会看到
// 已存在的目录并报冲突，而不是覆盖别人）。
func (s *Store) abandonRecordLayout(layout recordLayout) {
	_ = storage.RemoveOwnedDirectory(layout.ownerDirectory)
}

// ensureRecordLayoutDirectories 创建 Record scope 的 rules/values 目录链。
func (s *Store) ensureRecordLayoutDirectories(paths ownerPaths) error {
	for _, directory := range []string{
		paths.rulesDirectory,
		paths.revisionsDir,
		paths.valuesDir,
		paths.snapshotsDir,
	} {
		if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
			return stateIOError("ensure-layout", storage.ReasonOf(err))
		}
	}
	return nil
}

// headFacts 是可发布 HEAD 的事实投影。
//
// 两种 HEAD（Session/Record）在发布逻辑上只需要 desired、materialized、清理标记与 activeRound 身份；
// 用一份投影让退休义务计算与字节比较只有一份实现。
type headFacts struct {
	hasHead              bool
	isRecord             bool
	desired              ContentRevision
	materialized         *ContentRevision
	recordCleanupPending bool
	activeRoundID        string
	valueCleanupPending  []int
}

// encode 输出该事实对应的 canonical HEAD 字节。
func (f headFacts) encode(pending []int) ([]byte, error) {
	if f.isRecord {
		head := RecordHead{
			SchemaVersion:       SchemaVersion,
			Desired:             f.desired,
			ValueCleanupPending: pending,
		}
		if f.activeRoundID != "" {
			head.ActiveRound = &RecordActiveRound{RoundID: f.activeRoundID, Materialized: f.materialized}
		}
		return encodeRecordHead(head)
	}
	return encodeSessionHead(SessionHead{
		SchemaVersion:        SchemaVersion,
		Desired:              f.desired,
		Materialized:         f.materialized,
		RecordCleanupPending: f.recordCleanupPending,
		ValueCleanupPending:  pending,
	})
}

// headFactsOf 从一次读取结果提取发布所需的事实。
func headFactsOf(snapshot currentSnapshot) (headFacts, error) {
	if !snapshot.HasHead {
		return headFacts{}, nil
	}
	switch typed := snapshot.Head.(type) {
	case SessionHead:
		return headFacts{
			hasHead:              true,
			desired:              typed.Desired,
			materialized:         typed.Materialized,
			recordCleanupPending: typed.RecordCleanupPending,
			valueCleanupPending:  typed.ValueCleanupPending,
		}, nil
	case RecordHead:
		facts := headFacts{
			hasHead:             true,
			isRecord:            true,
			desired:             typed.Desired,
			materialized:        recordMaterialized(typed),
			valueCleanupPending: typed.ValueCleanupPending,
		}
		if typed.ActiveRound != nil {
			facts.activeRoundID = typed.ActiveRound.RoundID
		}
		return facts, nil
	default:
		return headFacts{}, stateInvalidError("$", "HEAD_SCOPE_MISMATCH")
	}
}

// publishHead 是 HEAD 发布的唯一实现。
//
// 步骤固定：校验 next 的引用内容存在 → 校验 desired 不回退 → 收敛旧的退休义务 → 计算本次新退休的
// Value 快照 → 写入 HEAD（必要时带 pending）→ 逐项删除 → 清 pending。任何一个 effect 前都复核锁。
func (s *Store) publishHead(scope Scope, paths ownerPaths, current currentSnapshot, next headFacts, handle *lock.Handle) error {
	if err := s.assertSessionLock(handle, scope.SessionID()); err != nil {
		return err
	}
	currentFacts, err := headFactsOf(current)
	if err != nil {
		return err
	}
	referenced := referencedValues(next.desired, next.materialized)
	if _, err := s.readContent(paths, next.desired); err != nil {
		return err
	}
	if next.materialized != nil && !next.materialized.Equal(next.desired) {
		if _, err := s.readContent(paths, *next.materialized); err != nil {
			return err
		}
	}
	if current.HasHead {
		if next.desired.RulesRevision < currentFacts.desired.RulesRevision ||
			next.desired.ValuesRevision < currentFacts.desired.ValuesRevision {
			return stateInvalidError("$.desired", "HEAD_DESIRED_REVISION_REGRESSED")
		}
		for _, revision := range currentFacts.valueCleanupPending {
			if _, still := referenced[revision]; still {
				return stateInvalidError("$.valueCleanupPending", "HEAD_VALUE_SNAPSHOT_RETIRED")
			}
		}
	}
	// 旧的退休义务先按精确编号删除；删除是幂等的（文件可能已被上次 attempt 删掉）。清掉后 current
	// 的字节视图等价于“没有 pending”，因此后面的写盘比较不会因为历史标记而重复写 HEAD。
	for _, revision := range currentFacts.valueCleanupPending {
		if err := s.removeValueSnapshot(paths, revision); err != nil {
			return err
		}
	}
	currentFacts.valueCleanupPending = nil
	currentBytes, err := currentFacts.encode(nil)
	if err != nil {
		return err
	}
	retired := s.retiredValueSnapshots(currentFacts, referenced)
	publication := next.valueCleanupPending
	if len(retired) > 0 {
		pending := append([]int(nil), retired...)
		sort.Ints(pending)
		publication = pending
	}
	contents, err := next.encode(publication)
	if err != nil {
		return err
	}
	if !current.HasHead || !bytes.Equal(currentBytes, contents) {
		if err := s.ensureOwnerLayout(paths); err != nil {
			return err
		}
		if err := s.atomicWriteHead(paths, contents, handle, scope.SessionID()); err != nil {
			return err
		}
	}
	if len(publication) == 0 {
		return nil
	}
	for _, revision := range publication {
		if err := s.removeValueSnapshot(paths, revision); err != nil {
			return err
		}
	}
	clean, err := next.encode(nil)
	if err != nil {
		return err
	}
	return s.atomicWriteHead(paths, clean, handle, scope.SessionID())
}

// retiredValueSnapshots 返回本次发布后不再被引用、需要删除的 Value 快照编号。
//
// 只有 current 的 desired/materialized 两个组合会引用快照（保留语义就是“两份”），因此这里枚举它们
// 并剔除仍被 next 引用的编号即可；不做目录扫描，也不猜历史编号。
func (s *Store) retiredValueSnapshots(current headFacts, referenced map[int]struct{}) []int {
	candidates := make([]int, 0, 2)
	if current.hasHead {
		candidates = append(candidates, current.desired.ValuesRevision)
	}
	if current.materialized != nil {
		candidates = append(candidates, current.materialized.ValuesRevision)
	}
	seen := make(map[int]struct{}, len(candidates))
	result := make([]int, 0, len(candidates))
	for _, revision := range candidates {
		if _, still := referenced[revision]; still {
			continue
		}
		if _, duplicate := seen[revision]; duplicate {
			continue
		}
		seen[revision] = struct{}{}
		result = append(result, revision)
	}
	sort.Ints(result)
	return result
}

// referencedValues 返回一个组合引用的 Value 快照编号集合。
func referencedValues(desired ContentRevision, materialized *ContentRevision) map[int]struct{} {
	referenced := map[int]struct{}{desired.ValuesRevision: {}}
	if materialized != nil {
		referenced[materialized.ValuesRevision] = struct{}{}
	}
	return referenced
}

// atomicWriteHead 在 rename 之前复核锁，然后原子替换 HEAD。
func (s *Store) atomicWriteHead(paths ownerPaths, contents []byte, handle *lock.Handle, sessionID string) error {
	if err := storage.AtomicWritePrivateFileGuarded(paths.headFile, contents, func() error {
		return s.assertSessionLock(handle, sessionID)
	}); err != nil {
		return stateIOError("publish-head", storage.ReasonOf(err))
	}
	return nil
}

// removeValueSnapshot 删除一个已不再是任何 HEAD 组合引用目标的 Value 快照。
//
// 它只接受精确编号：路径由 revision 编号推导，删除前拒绝符号链接与非普通文件；文件已不存在视为
// 完成（上一次 attempt 可能刚删完就崩溃）。
func (s *Store) removeValueSnapshot(paths ownerPaths, revision int) error {
	path, err := paths.snapshotFile(revision)
	if err != nil {
		return err
	}
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		return stateIOError("remove-value-snapshot", storage.ReasonOf(err))
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return stateIOError("remove-value-snapshot", "SNAPSHOT_NOT_REGULAR")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return stateIOError("remove-value-snapshot", storage.ReasonOf(err))
	}
	if err := storage.SyncDirectory(paths.snapshotsDir); err != nil {
		return stateIOError("remove-value-snapshot", storage.ReasonOf(err))
	}
	return nil
}

// createRuleRevision 发布 immutable revision（create-if-absent）。
func (s *Store) createRuleRevision(paths ownerPaths, input RevisionInput) (RuleRevision, error) {
	revision, err := normalizeRuleRevision(RuleRevision{
		SchemaVersion:        ruleRevisionSchemaVersion,
		LastSequence:         input.Rules.LastSequence,
		Revision:             input.Revision,
		Rules:                input.Rules.Rules,
		Operation:            input.Operation,
		OperationID:          input.OperationID,
		CreatedAt:            input.CreatedAt,
		RoundID:              input.RoundID,
		ApplyMode:            input.ApplyMode,
		RestoredFromRevision: input.RestoredFromRevision,
	})
	if err != nil {
		return RuleRevision{}, err
	}
	if _, err := rules.CheckLimits(rules.Set{Rules: revision.Rules, LastSequence: revision.LastSequence}, s.limits); err != nil {
		return RuleRevision{}, err
	}
	path, err := paths.revisionFile(revision.Revision)
	if err != nil {
		return RuleRevision{}, err
	}
	document, err := encodeRuleRevision(revision)
	if err != nil {
		return RuleRevision{}, err
	}
	if err := storage.CreatePrivateFileExclusive(path, document); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return RuleRevision{}, errAlreadyExists{reason: "REVISION_ALREADY_EXISTS"}
		}
		return RuleRevision{}, stateIOError("create-revision", storage.ReasonOf(err))
	}
	return revision, nil
}

// readRuleRevision 按精确编号读取一条 revision。
func (s *Store) readRuleRevision(paths ownerPaths, revision int) (rules.Set, error) {
	return s.readRules(paths, revision)
}

// ensureRuleRevision 在目标编号缺失时发布 revision，已存在时只接受同内容。
//
// 它用于初始 revision 0：上次崩溃可能已经写下 revision 0 但没发布 HEAD，此时继续发布 HEAD 是幂等的。
func (s *Store) ensureRuleRevision(paths ownerPaths, input RevisionInput, expect ContentRevision) error {
	if _, err := s.createRuleRevision(paths, input); err != nil {
		if !isAlreadyExists(err) {
			return err
		}
		existing, readErr := s.readRuleRevision(paths, input.Revision)
		if readErr != nil {
			return readErr
		}
		if !sameRules(existing, input.Rules) {
			return stateInvalidError("$.revision", "REVISION_CONTENT_MISMATCH")
		}
	}
	_ = expect
	return nil
}

// createValueSnapshot 发布一份 immutable Value 快照（create-if-absent）。
func (s *Store) createValueSnapshot(paths ownerPaths, revision int, set values.Set) error {
	canonical, err := canonicalValueSet(set, s.limits)
	if err != nil {
		return err
	}
	snapshot := ValueSnapshot{SchemaVersion: valueSnapshotSchemaVersion, Revision: revision}
	for _, item := range canonical.Values {
		snapshot.Values = append(snapshot.Values, ValueItem{Name: item.Name, Value: item.Value, UpdatedAt: item.UpdatedAt, Origin: item.Origin})
	}
	document, err := encodeValueSnapshot(snapshot)
	if err != nil {
		return err
	}
	path, err := paths.snapshotFile(revision)
	if err != nil {
		return err
	}
	if err := storage.CreatePrivateFileExclusive(path, document); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return errAlreadyExists{reason: "SNAPSHOT_ALREADY_EXISTS"}
		}
		return stateIOError("create-value-snapshot", storage.ReasonOf(err))
	}
	return nil
}

// ensureValueSnapshot 在目标编号缺失时发布快照，已存在时只接受同内容。
func (s *Store) ensureValueSnapshot(paths ownerPaths, revision int, set values.Set) error {
	if err := s.createValueSnapshot(paths, revision, set); err != nil {
		if !isAlreadyExists(err) {
			return err
		}
		existing, readErr := s.readValues(paths, revision)
		if readErr != nil {
			return readErr
		}
		if !sameValues(existing, set) {
			return stateInvalidError("$.revision", "SNAPSHOT_CONTENT_MISMATCH")
		}
	}
	return nil
}

// canonicalValueSet 校验并返回当前 generation 允许发布的 canonical ValueSet。
func canonicalValueSet(set values.Set, limits config.Limits) (values.Set, error) {
	sources := make([]values.Source, 0, len(set.Values))
	for _, item := range set.Values {
		sources = append(sources, values.Source{Name: item.Name, Value: item.Value, UpdatedAt: item.UpdatedAt, Origin: item.Origin})
	}
	return values.NewSet(sources, limits)
}

// sameRules 判断两个 canonical RuleSet 的内容是否相同。
func sameRules(left, right rules.Set) bool {
	if left.LastSequence != right.LastSequence || len(left.Rules) != len(right.Rules) {
		return false
	}
	for index := range left.Rules {
		if left.Rules[index] != right.Rules[index] {
			return false
		}
	}
	return true
}

// sameValues 判断两个 canonical ValueSet 的内容是否相同。
//
// 比较 logical name、canonical 正文与来源：updatedAt 是元数据，内容没变时不应产生新 revision。
func sameValues(left, right values.Set) bool {
	if len(left.Values) != len(right.Values) {
		return false
	}
	for index := range left.Values {
		if left.Values[index].Name != right.Values[index].Name || left.Values[index].Value != right.Values[index].Value || left.Values[index].Origin != right.Values[index].Origin {
			return false
		}
	}
	return true
}

// errAlreadyExists 表示不可变目标已经存在。
type errAlreadyExists struct {
	reason string
}

// Error 返回稳定说明。
func (e errAlreadyExists) Error() string {
	return "config store: target already exists (" + e.reason + ")"
}

// isAlreadyExists 判断错误是否为 create-if-absent 冲突。
func isAlreadyExists(err error) bool {
	var exists errAlreadyExists
	return errors.As(err, &exists)
}

// isNotExist 判断错误是否只是“路径还不存在”。
func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// AppendRecordRules 内容幂等地发布一条新的 Record Rules revision，并推进 desired.rulesRevision。
//
// 它只写本地 canonical 权威源：Record 是否 active、是否要物化到 Record active list 由命令层决定。
// `activeRound` 与它的 materialized checkpoint 原样保留，避免 Rules mutation 顺手改写 Round 事实。
func (s *Store) AppendRecordRules(
	sessionID, recordName string,
	next rules.Set,
	meta RevisionMeta,
	handle *lock.Handle,
) (AppendResult, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return AppendResult{}, err
	}
	canonical, err := rules.CheckLimits(next, s.limits)
	if err != nil {
		return AppendResult{}, err
	}
	current, err := s.ReadRecordCurrent(sessionID, recordName)
	if err != nil {
		return AppendResult{}, err
	}
	if current == nil {
		return AppendResult{}, recordNotFoundError(recordName)
	}
	if sameRules(canonical, current.Desired.Rules) {
		return AppendResult{Revision: current.Head.Desired, Changed: false}, nil
	}
	scope, err := RecordScope(sessionID, recordName)
	if err != nil {
		return AppendResult{}, err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.ensureOwnerLayout(paths); err != nil {
		return AppendResult{}, err
	}
	nextRevision := current.Head.Desired.RulesRevision + 1
	if _, err := s.createRuleRevision(paths, RevisionInput{
		Revision:             nextRevision,
		Rules:                canonical,
		Operation:            meta.Operation,
		OperationID:          meta.OperationID,
		CreatedAt:            meta.CreatedAt,
		RoundID:              meta.RoundID,
		ApplyMode:            meta.ApplyMode,
		RestoredFromRevision: meta.RestoredFromRevision,
	}); err != nil {
		if !isAlreadyExists(err) {
			return AppendResult{}, err
		}
		// 与 Session scope 相同：只接受内容完全相同的精确 orphan，否则编号已对应另一份内容。
		existing, readErr := s.readRuleRevision(paths, nextRevision)
		if readErr != nil {
			return AppendResult{}, readErr
		}
		if !sameRules(existing, canonical) {
			return AppendResult{}, stateInvalidError("$.revision", "REVISION_CONTENT_MISMATCH")
		}
	}
	desired := ContentRevision{
		RulesRevision:  nextRevision,
		ValuesRevision: current.Head.Desired.ValuesRevision,
	}
	snapshot, err := s.readCurrent(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.publishHead(scope, paths, snapshot, recordFacts(desired, current.Head), handle); err != nil {
		return AppendResult{}, err
	}
	return AppendResult{Revision: desired, Changed: true}, nil
}

// AppendRecordValues 内容幂等地发布一份新的 Record Value 快照，并推进 desired.valuesRevision。
func (s *Store) AppendRecordValues(
	sessionID, recordName string,
	next values.Set,
	meta RevisionMeta,
	handle *lock.Handle,
) (AppendResult, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return AppendResult{}, err
	}
	canonical, err := canonicalValueSet(next, s.limits)
	if err != nil {
		return AppendResult{}, err
	}
	current, err := s.ReadRecordCurrent(sessionID, recordName)
	if err != nil {
		return AppendResult{}, err
	}
	if current == nil {
		return AppendResult{}, recordNotFoundError(recordName)
	}
	if sameValues(canonical, current.Desired.Values) {
		return AppendResult{Revision: current.Head.Desired, Changed: false}, nil
	}
	scope, err := RecordScope(sessionID, recordName)
	if err != nil {
		return AppendResult{}, err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.ensureOwnerLayout(paths); err != nil {
		return AppendResult{}, err
	}
	nextRevision := current.Head.Desired.ValuesRevision + 1
	if err := s.createValueSnapshot(paths, nextRevision, canonical); err != nil {
		if !isAlreadyExists(err) {
			return AppendResult{}, err
		}
		existing, readErr := s.readValues(paths, nextRevision)
		if readErr != nil {
			return AppendResult{}, readErr
		}
		if !sameValues(existing, canonical) {
			return AppendResult{}, stateInvalidError("$.revision", "SNAPSHOT_CONTENT_MISMATCH")
		}
	}
	desired := ContentRevision{
		RulesRevision:  current.Head.Desired.RulesRevision,
		ValuesRevision: nextRevision,
	}
	snapshot, err := s.readCurrent(scope)
	if err != nil {
		return AppendResult{}, err
	}
	if err := s.publishHead(scope, paths, snapshot, recordFacts(desired, current.Head), handle); err != nil {
		return AppendResult{}, err
	}
	return AppendResult{Revision: desired, Changed: true}, nil
}

// recordFacts 把 Record HEAD 的 Round 事实与新的 desired 组合投影成可发布事实。
//
// 它只搬运已有证据：activeRound 的身份和 materialized checkpoint 不属于 Rules/Values mutation。
func recordFacts(desired ContentRevision, head RecordHead) headFacts {
	facts := headFacts{
		isRecord:     true,
		desired:      desired,
		materialized: recordMaterialized(head),
	}
	if head.ActiveRound != nil {
		facts.activeRoundID = head.ActiveRound.RoundID
	}
	return facts
}
