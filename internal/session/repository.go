package session

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// LockAsserter 是“写前复核调用方仍持有对应锁”的窄端口。
//
// 生产实现是 internal/storage/lock 的 Locker；测试可以注入失败，用来验证遗漏锁或锁已丢失时写入被
// 拒绝。state 仓库不自己获取锁：锁的获取顺序与生命周期属于命令层。
type LockAsserter interface {
	// AssertOwned 在 handle 已不再拥有 canonical 锁目录时返回错误（SESSION_LOCK_LOST）。
	AssertOwned(handle *lock.Handle) error
}

// RepositoryOptions 是 session 仓库的依赖注入点。
type RepositoryOptions struct {
	// Paths 是 go-v1 状态布局；必须由 storage.NewPaths 构造。
	Paths storage.Paths
	// Locks 是写前锁复核端口；必填，否则写入无法证明互斥。
	Locks LockAsserter
}

// Repository 是 `sessions/<uuid>/session.json` 与 `names/<name>.json` 的持久化入口。
//
// 它只做三件事：严格读取、在持锁前提下做 revision CAS 写入、为 list 提供不因单条目损坏而整体失败的
// 枚举。它不获取锁、不删除已有 Session 数据、不判断 Session 是否可 kill；唯一会删除的是自己刚创建
// 却未能写入成功的空 session 目录，以便重试。
type Repository struct {
	paths storage.Paths
	locks LockAsserter
}

// StateListItem 是 list 枚举的一个条目。
//
// 单个条目损坏时只填充该条目的 Err，让 list 命令能把“这个 Session 不可读”和“整个 namespace 不可读”
// 区分开；具体输出投影属于 list 命令。
type StateListItem struct {
	// SessionID 是 session 目录名；非法目录名同样会出现在这里。
	SessionID string
	// State 是成功解析的状态；Err 为 nil 时非 nil。
	State State
	// Err 是该条目自身的问题。
	Err *protocol.Error
}

// NewRepository 构造仓库。
func NewRepository(options RepositoryOptions) (*Repository, error) {
	if options.Paths.Root() == "" {
		return nil, errors.New("session: storage paths are required")
	}
	if options.Locks == nil {
		return nil, errors.New("session: lock asserter is required")
	}
	return &Repository{paths: options.Paths, locks: options.Locks}, nil
}

// StatePath 返回某个 UUID 的 state 文件路径。
func (r *Repository) StatePath(sessionID string) (string, error) {
	directory, err := r.sessionDirectory(sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(directory, "session.json"), nil
}

// ReadState 读取指定 UUID 的 durable state。
//
// 不存在返回 (nil, nil)：调用方据此区分“没有这个 Session”和“状态损坏”。读取前执行目录类型、
// 非符号链接、普通文件与字节上限校验，任何可疑条目都 fail closed。
func (r *Repository) ReadState(sessionID string) (State, error) {
	if !ValidSessionID(sessionID) {
		return nil, stateIOError("read-state", "SESSION_ID_INVALID")
	}
	path, err := r.StatePath(sessionID)
	if err != nil {
		return nil, err
	}
	present, err := r.directoryExists(filepath.Dir(path))
	if err != nil || !present {
		return nil, err
	}
	return r.readStateFile(path, sessionID)
}

// ReadNameRecord 读取 name 索引记录。
//
// 不存在返回 (nil, nil)。记录内容与文件名不一致、schema 不可信或超出上限都返回
// `SESSION_NAME_INDEX_CORRUPT`，绝不按 name 猜测 UUID。
func (r *Repository) ReadNameRecord(name string) (*NameRecord, error) {
	path, err := r.nameRecordPath(name)
	if err != nil {
		return nil, err
	}
	present, err := r.directoryExists(r.paths.NamesRoot())
	if err != nil || !present {
		return nil, err
	}
	data, err := storage.ReadPrivateFileLimited(path, MaxNameRecordBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if storage.ReasonOf(err) == "FILE_TOO_LARGE" {
			return nil, nameIndexCorruptError(name, "record-over-limit")
		}
		return nil, stateIOError("read-name-record", storage.ReasonOf(err))
	}
	record, err := DecodeNameRecord(name, data)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// CreateState 在调用方持有 session-name 锁时发布初始 creating state。
//
// 发布顺序固定：name 记录交叉校验 → 认领/复用尚无 state 的快照目录 → 完整快照写并读回 → 原子写 state →
// 重新读回逐字节确认。只有重新读回成功，调用方才允许开始 storage/config/process 等外部副作用。
func (r *Repository) CreateState(nameLock *lock.Handle, initial State, snapshots ...CreationSnapshot) error {
	if initial == nil {
		return stateSchemaError("$", "nil-state")
	}
	meta := initial.Identity()
	if err := r.assertLock(nameLock, storage.SessionNameLockResource(meta.Name)); err != nil {
		return err
	}
	if err := ValidateTransition(nil, initial); err != nil {
		return err
	}
	record, err := r.ReadNameRecord(meta.Name)
	if err != nil {
		return err
	}
	if record == nil || record.SessionID != meta.ID || record.CreationOperationID != meta.CreationOperationID {
		// 没有 matching reservation 就不允许创建初始 state：否则同一 name 可能被两个 UUID 同时占用。
		return nameIndexCorruptError(meta.Name, "reservation-missing")
	}
	if record.Phase != NamePhaseReserved {
		// active 记录指向缺失 state 只能来自 kill 或损坏；此时重建初始 state 会绕过 kill 语义。
		return nameIndexCorruptError(meta.Name, "reservation-not-reserved")
	}
	document, err := EncodeState(initial)
	if err != nil {
		return err
	}
	directory, err := r.sessionDirectory(meta.ID)
	if err != nil {
		return err
	}
	if err := r.ensureSessionsLayout(); err != nil {
		return err
	}
	creating := initial.(*CreatingState)
	hasSnapshot := creating.Operation.ProfileSnapshot != nil
	if creating.Operation.Profiles != nil && !hasSnapshot {
		return stateSchemaError("$.profileSnapshot", "snapshot-required")
	}
	if len(snapshots) > 1 || (hasSnapshot && len(snapshots) != 1) || (!hasSnapshot && len(snapshots) != 0) {
		return stateSchemaError("$.profileSnapshot", "snapshot-required")
	}
	if err := r.prepareCreationDirectory(directory, hasSnapshot); err != nil {
		return err
	}
	if hasSnapshot {
		if err := r.publishCreationSnapshot(nameLock, initial, snapshots[0]); err != nil {
			return err
		}
	}
	path := filepath.Join(directory, "session.json")
	if err := storage.AtomicWritePrivateFileGuarded(path, document, func() error {
		if err := r.assertLock(nameLock, storage.SessionNameLockResource(meta.Name)); err != nil {
			return err
		}
		if info, err := storage.LstatIfPresent(path); err != nil {
			return err
		} else if info != nil {
			return conflictError("create-state", "state-exists")
		}
		return nil
	}); err != nil {
		abandonEmptyDirectory(directory)
		return stateIOError("create-state", storage.ReasonOf(err))
	}
	written, err := storage.ReadPrivateFileLimited(path, MaxStateBytes)
	if err != nil {
		return stateIOError("create-state-readback", storage.ReasonOf(err))
	}
	if !bytes.Equal(written, document) {
		return stateIOError("create-state-readback", "STATE_POST_WRITE_MISMATCH")
	}
	return nil
}

// abandonEmptyDirectory 删除本次独占创建但未写入成功的空目录。
//
// 目录本身是 create-if-absent 的认领标记；失败后不清理会让该 UUID 既没有 state、也无法重试创建。
// 只删除空目录（os.Remove 对非空目录失败），绝不动已有内容。
func abandonEmptyDirectory(directory string) {
	_ = os.Remove(directory)
}

// CompareAndSwapState 在调用方持有 session 锁时执行 revision CAS 写入。
//
// 三项都必须成立才写：调用方仍持有该 UUID 的锁、磁盘上的 revision 等于调用方读到的值、next 与当前
// 状态的迁移合法。任何一项不成立都拒绝写，不覆盖他人或更新版本的 state。
func (r *Repository) CompareAndSwapState(sessionLock *lock.Handle, expectRevision int, next State) error {
	if next == nil {
		return stateSchemaError("$", "nil-state")
	}
	meta := next.Identity()
	if err := r.assertLock(sessionLock, storage.SessionLockResource(meta.ID)); err != nil {
		return err
	}
	if expectRevision < 1 {
		return conflictError("compare-and-swap", "EXPECTATION_INVALID")
	}
	current, err := r.ReadState(meta.ID)
	if err != nil {
		return err
	}
	if current == nil {
		return conflictError("compare-and-swap", "STATE_ABSENT")
	}
	if current.Identity().Revision != expectRevision {
		return conflictError("compare-and-swap", "STATE_REVISION_MISMATCH")
	}
	if err := ValidateTransition(current, next); err != nil {
		return err
	}
	if err := r.assertNameIndexMatches(next); err != nil {
		return err
	}
	document, err := EncodeState(next)
	if err != nil {
		return err
	}
	path, err := r.StatePath(meta.ID)
	if err != nil {
		return err
	}
	if err := storage.AtomicWritePrivateFile(path, document); err != nil {
		return stateIOError("compare-and-swap", storage.ReasonOf(err))
	}
	written, err := storage.ReadPrivateFileLimited(path, MaxStateBytes)
	if err != nil {
		return stateIOError("compare-and-swap-readback", storage.ReasonOf(err))
	}
	if !bytes.Equal(written, document) {
		return stateIOError("compare-and-swap-readback", "STATE_POST_WRITE_MISMATCH")
	}
	return nil
}

// CreateNameRecord 在调用方持有 session-name 锁时发布 reserved 记录。
//
// 它使用 create-if-absent 语义：已存在同名记录时返回冲突而不是覆盖，避免两个并发 `new` 互改映射。
func (r *Repository) CreateNameRecord(nameLock *lock.Handle, record NameRecord) error {
	if err := r.assertLock(nameLock, storage.SessionNameLockResource(record.Name)); err != nil {
		return err
	}
	if record.Phase != NamePhaseReserved || record.CreatedAt != record.UpdatedAt {
		return stateSchemaError("$.phase", "initial-name-record-invalid")
	}
	document, err := EncodeNameRecord(record)
	if err != nil {
		return err
	}
	if err := r.ensureNamesLayout(); err != nil {
		return err
	}
	path, err := r.nameRecordPath(record.Name)
	if err != nil {
		return err
	}
	if err := createFileExclusive(path, document); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return conflictError("create-name-record", "NAME_RECORD_EXISTS")
		}
		return stateIOError("create-name-record", storage.ReasonOf(err))
	}
	return nil
}

// UpdateNameRecord 在调用方持有 session-name 锁时更新记录（reserved → active）。
//
// 身份字段不可变，active 记录不得 repoint 到另一个 UUID；激活时还要求目标 state 确实存在并与记录
// 一致，避免先发布 active 才发现 state 不可读。
func (r *Repository) UpdateNameRecord(nameLock *lock.Handle, next NameRecord) error {
	if err := r.assertLock(nameLock, storage.SessionNameLockResource(next.Name)); err != nil {
		return err
	}
	current, err := r.ReadNameRecord(next.Name)
	if err != nil {
		return err
	}
	if current == nil {
		return conflictError("update-name-record", "NAME_RECORD_ABSENT")
	}
	switch {
	case current.SessionID != next.SessionID:
		return conflictError("update-name-record", "NAME_RECORD_IDENTITY_CHANGED")
	case current.CreationOperationID != next.CreationOperationID:
		return conflictError("update-name-record", "NAME_RECORD_IDENTITY_CHANGED")
	case current.CreatedAt != next.CreatedAt:
		return conflictError("update-name-record", "NAME_RECORD_IDENTITY_CHANGED")
	case next.UpdatedAt < current.UpdatedAt:
		return conflictError("update-name-record", "NAME_RECORD_UPDATED_AT_REGRESSED")
	}
	if current.Phase == NamePhaseActive {
		frozen := next
		frozen.UpdatedAt = current.UpdatedAt
		if frozen != *current {
			// active 记录只允许刷新 updatedAt；出现其它差异说明有写入方试图 repoint。
			return conflictError("update-name-record", "ACTIVE_NAME_REPOINT_FORBIDDEN")
		}
	}
	if next.Phase == NamePhaseActive {
		state, readErr := r.ReadState(next.SessionID)
		if readErr != nil {
			return readErr
		}
		if state == nil {
			return nameIndexCorruptError(next.Name, "active-record-without-state")
		}
		if err := crossCheckNameRecord(state, &next); err != nil {
			return err
		}
	}
	document, err := EncodeNameRecord(next)
	if err != nil {
		return err
	}
	path, err := r.nameRecordPath(next.Name)
	if err != nil {
		return err
	}
	if err := storage.AtomicWritePrivateFile(path, document); err != nil {
		return stateIOError("update-name-record", storage.ReasonOf(err))
	}
	return nil
}

// DeleteCreatingState 删除一次已完整回滚的 `session.new` 留下的 creating state。
//
// 只允许删除 lifecycle 为 creating 且 revision 等于调用方读到的值的 state：running/stopped 等状态
// 必须由各自的 lifecycle 命令收敛，不能被创建回滚顺手删除。目录本身只有在删除 state 后为空时才
// 移除；出现其它文件说明该目录已不属于本次创建，保留并报错而不是递归删除。
// state 已 absent 时只补删除屏障和空目录清理，便于上次 unlink 后同步失败的重试。
func (r *Repository) DeleteCreatingState(sessionLock *lock.Handle, expectRevision int, sessionID string) error {
	if !ValidSessionID(sessionID) {
		return stateIOError("delete-creating-state", "SESSION_ID_INVALID")
	}
	if err := r.assertLock(sessionLock, storage.SessionLockResource(sessionID)); err != nil {
		return err
	}
	current, err := r.ReadState(sessionID)
	if err != nil {
		return err
	}
	if current != nil && current.Identity().Revision != expectRevision {
		return conflictError("delete-creating-state", "STATE_REVISION_MISMATCH")
	}
	if current != nil && current.Lifecycle() != StatusCreating {
		return transitionInvalidError("delete-state-requires-creating")
	}
	path, err := r.StatePath(sessionID)
	if err != nil {
		return err
	}
	if err := removeRegularFile(path); err != nil {
		return stateIOError("delete-creating-state", storage.ReasonOf(err))
	}
	directory := filepath.Dir(path)
	// name 释放依赖旧 state 不再复活；先确认 unlink，再删除空 UUID 目录并同步 sessions。
	// absent 重试也补屏障，不能把上次失败后的页缓存 ENOENT 当作已持久化。
	if err := storage.SyncDirectory(directory); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return stateIOError("delete-creating-state", storage.ReasonOf(err))
	}
	if err := os.Remove(directory); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return stateIOError("delete-creating-state", storage.ReasonOf(err))
	}
	if err := storage.SyncDirectory(filepath.Dir(directory)); err != nil {
		return stateIOError("delete-creating-state", storage.ReasonOf(err))
	}
	return nil
}

// DeleteNameRecord 删除 reserved 阶段的 name 记录，让回滚后的 name 可以重新预留。
//
// 现存记录只接受 reserved：active 记录的删除属于 kill 的 name finalization，不能由创建回滚代劳；
// 记录指向的 UUID 也必须与调用方给出的 session 一致，避免误删后来者的映射。已 absent 的重试仍同步 names。
func (r *Repository) DeleteNameRecord(nameLock *lock.Handle, name, sessionID string) error {
	if !ValidSessionID(sessionID) {
		return stateIOError("delete-name-record", "SESSION_ID_INVALID")
	}
	if err := r.assertLock(nameLock, storage.SessionNameLockResource(name)); err != nil {
		return err
	}
	current, err := r.ReadNameRecord(name)
	if err != nil {
		return err
	}
	if current != nil && current.SessionID != sessionID {
		return conflictError("delete-name-record", "NAME_RECORD_IDENTITY_CHANGED")
	}
	if current != nil && current.Phase != NamePhaseReserved {
		return transitionInvalidError("delete-name-record-requires-reserved")
	}
	path, err := r.nameRecordPath(name)
	if err != nil {
		return err
	}
	if err := removeRegularFile(path); err != nil {
		return stateIOError("delete-name-record", storage.ReasonOf(err))
	}
	// 回滚释放名称前确认删除持久化；absent 重试仍补齐可能失败的屏障。
	if err := storage.SyncDirectory(filepath.Dir(path)); err != nil {
		return stateIOError("delete-name-record", storage.ReasonOf(err))
	}
	return nil
}

// DeleteKilledNameRecord 在 kill 收尾时删除仍指向已删除 Session 的 name 映射。
//
// 与 DeleteNameRecord 不同，它接受 active 记录：kill 在 session state 删除前始终保留 name mapping，
// 只有 state 已经确认不存在时才允许在这里收尾。三重校验保证不会误删后来者的映射：
// 持有该 name 的锁、记录仍指向调用方给出的 sessionID、且该 UUID 的 state 已经不存在。
// 记录已指向别的 UUID 时返回冲突，绝不按 name 猜测或自动 repoint。已 absent 时仍同步 names，
// 以便删除后目录同步失败的重试能在 finalized receipt 发布前补齐持久化屏障。
func (r *Repository) DeleteKilledNameRecord(nameLock *lock.Handle, name, sessionID string) error {
	if !ValidSessionID(sessionID) {
		return stateIOError("delete-killed-name-record", "SESSION_ID_INVALID")
	}
	if err := r.assertLock(nameLock, storage.SessionNameLockResource(name)); err != nil {
		return err
	}
	current, err := r.ReadNameRecord(name)
	if err != nil {
		return err
	}
	if current != nil && current.SessionID != sessionID {
		return conflictError("delete-killed-name-record", "NAME_RECORD_IDENTITY_CHANGED")
	}
	state, err := r.ReadState(sessionID)
	if err != nil {
		return err
	}
	if state != nil {
		// state 仍存在说明 kill 还没删除 durable 证据（或已被别的操作重建）：不允许先删 name 映射，
		// 否则同名 `new` 会在旧 state 仍存在时拿到一个“已释放”的名字。
		return conflictError("delete-killed-name-record", "SESSION_STATE_PRESENT")
	}
	path, err := r.nameRecordPath(name)
	if err != nil {
		return err
	}
	if err := removeRegularFile(path); err != nil {
		return stateIOError("delete-killed-name-record", storage.ReasonOf(err))
	}
	// finalized receipt 依赖 name 删除已持久化。即使重试时已 absent，也要补齐上次可能失败的屏障。
	if err := storage.SyncDirectory(filepath.Dir(path)); err != nil {
		return stateIOError("delete-killed-name-record", storage.ReasonOf(err))
	}
	return nil
}

// removeRegularFile 删除一个确认是普通文件的 owned 文件。
//
// 先 lstat 再删除：符号链接或非普通文件立即失败，绝不跟随链接删除别人的数据。不存在不算失败。
func removeRegularFile(path string) error {
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		return err
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return &storage.UnsafeEntryError{Reason: "FILE_NOT_REGULAR"}
	}
	return os.Remove(path)
}

// ListStates 枚举全部 Session 的 durable state。
//
// 它是唯一允许遍历 session 目录的只读入口：单个条目损坏只填充该条目的 Err，不中断枚举；namespace
// 本身不可读（根目录不是目录、条目数超限）才返回整体错误。顺序按 UUID 升序，最终展示顺序由 list
// 命令决定。
func (r *Repository) ListStates() ([]StateListItem, error) {
	rootPresent, err := r.directoryExists(r.paths.Root())
	if err != nil {
		return nil, err
	}
	if !rootPresent {
		return []StateListItem{}, nil
	}
	sessionsPresent, err := r.directoryExists(r.paths.SessionsRoot())
	if err != nil {
		return nil, err
	}
	if !sessionsPresent {
		return []StateListItem{}, nil
	}
	entries, err := os.ReadDir(r.paths.SessionsRoot())
	if err != nil {
		return nil, stateIOError("list-states", storage.ReasonOf(err))
	}
	if len(entries) > MaxEnumeration {
		return nil, stateIOError("list-states", "SESSION_ENUMERATION_LIMIT")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	items := make([]StateListItem, 0, len(entries))
	for _, entry := range entries {
		item := StateListItem{SessionID: entry.Name()}
		switch {
		case entry.Type()&os.ModeSymlink != 0 || !entry.IsDir():
			item.Err = stateIOError("list-states", "SESSION_ENUMERATION_ENTRY_INVALID")
		case !ValidSessionID(entry.Name()):
			item.Err = stateIOError("list-states", "SESSION_ENUMERATION_ENTRY_INVALID")
		default:
			state, readErr := r.ReadState(entry.Name())
			switch {
			case readErr != nil:
				item.Err = protocol.FromError(readErr)
			case state == nil:
				item.Err = stateIOError("list-states", "SESSION_ENUMERATION_STATE_MISSING")
			default:
				item.State = state
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// readStateFile 读取并校验一个 state 文件。
func (r *Repository) readStateFile(path, sessionID string) (State, error) {
	data, err := storage.ReadPrivateFileLimited(path, MaxStateBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if storage.ReasonOf(err) == "FILE_TOO_LARGE" {
			return nil, stateSchemaError("$", "state-over-limit")
		}
		return nil, stateIOError("read-state", storage.ReasonOf(err))
	}
	state, err := DecodeState(data)
	if err != nil {
		return nil, err
	}
	if state.Identity().ID != sessionID {
		// 目录名与内容必须是同一个 UUID：不一致意味着有人把别的 Session 拷贝进来。
		return nil, stateSchemaError("$.id", "session-id-mismatch")
	}
	return state, nil
}

// assertNameIndexMatches 校验 state 与 name 索引互相指向对方。
func (r *Repository) assertNameIndexMatches(state State) error {
	meta := state.Identity()
	record, err := r.ReadNameRecord(meta.Name)
	if err != nil {
		return err
	}
	if record == nil || record.SessionID != meta.ID || record.CreationOperationID != meta.CreationOperationID {
		return nameIndexCorruptError(meta.Name, "state-name-mismatch")
	}
	return nil
}

// crossCheckNameRecord 校验 state 与 name 记录的双向一致性。
func crossCheckNameRecord(state State, record *NameRecord) error {
	meta := state.Identity()
	if record.SessionID != meta.ID || record.Name != meta.Name || record.CreationOperationID != meta.CreationOperationID {
		return nameIndexCorruptError(meta.Name, "state-name-mismatch")
	}
	return nil
}

// assertLock 复核 handle 确实持有期望资源的锁。
func (r *Repository) assertLock(handle *lock.Handle, expected storage.LockResource) error {
	if handle == nil || !handle.Resource.Equal(expected) {
		return lockNotHeldError(expected, "HANDLE_INVALID")
	}
	if err := r.locks.AssertOwned(handle); err != nil {
		return protocol.FromError(err)
	}
	return nil
}

// directoryExists 校验路径是真实目录；不存在返回 (false, nil)。
func (r *Repository) directoryExists(path string) (bool, error) {
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		return false, stateIOError("stat", storage.ReasonOf(err))
	}
	if info == nil {
		return false, nil
	}
	if _, err := storage.AssertDirectory(path, "DIRECTORY_NOT_REAL"); err != nil {
		return false, stateIOError("stat", storage.ReasonOf(err))
	}
	return true, nil
}

// ensureSessionsLayout 创建并校验 sessions 根目录。
func (r *Repository) ensureSessionsLayout() error {
	if err := r.paths.EnsureRoot(); err != nil {
		return stateIOError("ensure-layout", storage.ReasonOf(err))
	}
	if err := storage.EnsurePrivateChildDirectory(r.paths.SessionsRoot()); err != nil {
		return stateIOError("ensure-layout", storage.ReasonOf(err))
	}
	return nil
}

// ensureNamesLayout 创建并校验 names 根目录。
func (r *Repository) ensureNamesLayout() error {
	if err := r.paths.EnsureRoot(); err != nil {
		return stateIOError("ensure-layout", storage.ReasonOf(err))
	}
	if err := storage.EnsurePrivateChildDirectory(r.paths.NamesRoot()); err != nil {
		return stateIOError("ensure-layout", storage.ReasonOf(err))
	}
	return nil
}

// sessionDirectory 返回 `sessions/<uuid>`，动态段先做 UUID 语法校验。
func (r *Repository) sessionDirectory(sessionID string) (string, error) {
	if !ValidSessionID(sessionID) {
		return "", stateIOError("session-directory", "SESSION_ID_INVALID")
	}
	return directChild(r.paths.SessionsRoot(), sessionID)
}

// nameRecordPath 返回 `names/<name>.json`，动态段先做 name 语法校验。
func (r *Repository) nameRecordPath(name string) (string, error) {
	if !ValidSessionName(name) {
		return "", stateIOError("name-record-path", "NAME_INVALID")
	}
	return directChild(r.paths.NamesRoot(), name+".json")
}

// directChild 只接受 parent 的直接子路径，拒绝分隔符与 `..` 拼接。
func directChild(parent, base string) (string, error) {
	if base == "" || base == "." || base == ".." || filepath.IsAbs(base) {
		return "", stateIOError("path", "PATH_SEGMENT_INVALID")
	}
	candidate := filepath.Join(parent, base)
	if filepath.Dir(candidate) != filepath.Clean(parent) || filepath.Base(candidate) != base {
		return "", stateIOError("path", "PATH_SEGMENT_INVALID")
	}
	return candidate, nil
}

// createFileExclusive 以“O_EXCL 认领 + rename 内容”发布一个 create-if-absent 私有文件。
//
// 不能用裸 rename：rename 会覆盖已有目标，无法表达“只允许一个占用者”。也不能先创建目标再慢慢写入：
// 读锁的进程（例如按 name 解析目标）不持 name 锁，会读到写了一半的 JSON。
//
// 因此分两步：先用 O_EXCL 原子认领 canonical 路径（失败即 EEXIST，说明别人已占用），再把已 fsync 的
// 临时文件 rename 到该路径。内容对读者是原子可见的，认领与内容替换之间只会短暂出现“空文件”，
// 读者会把它当作索引损坏而不是半截记录。
//
// 不使用 hard link：受限沙箱与部分文件系统会直接拒绝 link（EPERM），而硬链接是 lock 包已经明确
// 放弃的发布方式。
func createFileExclusive(target string, data []byte) error {
	directory := filepath.Dir(target)
	if _, err := storage.AssertDirectory(directory, "WRITE_PARENT_NOT_DIRECTORY"); err != nil {
		return err
	}
	token, err := NewUUIDv4()
	if err != nil {
		return err
	}
	temporary, err := directChild(directory, "."+filepath.Base(target)+"."+token+".tmp")
	if err != nil {
		return err
	}

	// 第一步：独占认领 canonical 路径。这一步是唯一的“谁占用这个 name”裁决点。
	claim, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, storage.PrivateFileMode)
	if err != nil {
		return err
	}
	if err := claim.Close(); err != nil {
		_ = os.Remove(target)
		return err
	}
	claimed := true
	published := false
	defer func() {
		// 认领成功但内容未落地时必须撤回认领，否则该 name 会被一个空记录永久占用。
		if claimed && !published {
			_ = os.Remove(target)
		}
	}()

	// 第二步：写入临时文件并 fsync，再原子替换刚才认领的路径。
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, storage.PrivateFileMode)
	if err != nil {
		return err
	}
	temporaryCreated := true
	defer func() {
		if temporaryCreated {
			_ = os.Remove(temporary)
		}
	}()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, target); err != nil {
		return err
	}
	temporaryCreated = false
	published = true
	return storage.SyncDirectory(directory)
}

// stateIOError 构造文件系统层面的稳定错误。
func stateIOError(operation, reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeStateIOFailed,
		"Session state operation failed", protocol.Object{"operation": operation, "reasonCode": reason})
}

// conflictError 构造 CAS/独占发布冲突错误。
func conflictError(operation, reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeStateConflict,
		"Session state was changed by another operation", protocol.Object{"operation": operation, "reasonCode": reason})
}

// lockNotHeldError 构造“无法证明持有锁”的错误。
func lockNotHeldError(resource storage.LockResource, reason string) *protocol.Error {
	details := protocol.Object{"resourceKind": string(resource.Kind), "reasonCode": reason}
	if resource.Validate() == nil {
		switch resource.Kind {
		case storage.LockResourceSession:
			details["sessionId"] = resource.SessionID
		case storage.LockResourceSessionName:
			details["name"] = resource.Name
		}
	}
	return protocol.NewError(protocol.CategoryOperational, CodeLockNotHeld,
		"Session mutation lock ownership was not proven", details)
}
