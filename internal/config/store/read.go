package store

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"w2x/internal/config/name"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/storage"
)

// SessionCurrent 是一次 Session scope 的完整读取结果。
//
// HasHead 为 false 表示检查点 1 遗留的旧 Session：此时 Desired 是虚拟的 `{0,0}` 空组合，调用方据此
// 在 start 时只校验正文等于 HTTPS 基线，第一次修改配置时才写 HEAD。Materialized 为 nil 表示尚无
// 已验证物化（包含“desired 就是最初的 {0,0}”）。
type SessionCurrent struct {
	// SessionID 是所属 Session。
	SessionID string
	// HasHead 表示磁盘上存在 HEAD。
	HasHead bool
	// Head 是 HEAD 内容；HasHead 为 false 时为虚拟 `{desired:{0,0}, materialized:null}`。
	Head SessionHead
	// Desired 是 desired 组合对应的 canonical 内容。
	Desired Content
	// Materialized 是最后验证通过的组合内容；nil 表示没有 verified materialization。
	Materialized *Content
}

// RecordCurrent 是一次 Record scope 的完整读取结果。
type RecordCurrent struct {
	// Head 是 Record Rule HEAD。
	Head RecordHead
	// Desired 是 Record 当前 canonical 内容。
	Desired Content
	// ActiveMaterialized 是 active Round 已验证的物化内容；idle 或 pending 时为 nil。
	ActiveMaterialized *Content
}

// ReadSessionCurrent 读取 Session 的 HEAD 及其引用的 Rules/Values 内容。
//
// HEAD 缺失不是损坏：检查点 1 的 Session 从未写过 HEAD，按 ADR 0017 的工程默认视为
// `desired = {0,0}` 且没有 verified materialization。HEAD 存在但引用的 revision/快照缺失、schema
// 不可信或交叉引用越界都 fail closed：从 Whistle 正文反推 canonical 内容会制造第二个权威源。
func (s *Store) ReadSessionCurrent(sessionID string) (*SessionCurrent, error) {
	scope, err := SessionScope(sessionID)
	if err != nil {
		return nil, err
	}
	result, err := s.readCurrent(scope)
	if err != nil {
		return nil, err
	}
	if !result.HasHead {
		return &SessionCurrent{
			SessionID: sessionID,
			HasHead:   false,
			Head: SessionHead{
				SchemaVersion: SchemaVersion,
				Desired:       ContentRevision{},
				Materialized:  nil,
			},
			Desired: EmptyContent(),
		}, nil
	}
	head, ok := result.Head.(SessionHead)
	if !ok {
		return nil, stateInvalidError("$", "HEAD_SCOPE_MISMATCH")
	}
	return &SessionCurrent{
		SessionID:    sessionID,
		HasHead:      true,
		Head:         head,
		Desired:      result.Desired,
		Materialized: result.Materialized,
	}, nil
}

// ReadRecordCurrent 读取 Record 的 HEAD 与内容。
//
// Record 不存在返回 (nil, nil)：调用方据此区分“没有这个 Record”和“Record 状态损坏”。
func (s *Store) ReadRecordCurrent(sessionID, recordName string) (*RecordCurrent, error) {
	scope, err := RecordScope(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return nil, err
	}
	present, err := assertDirectoryChain(paths.ownerDirectory)
	if err != nil || !present {
		return nil, err
	}
	result, err := s.readCurrent(scope)
	if err != nil {
		return nil, err
	}
	if !result.HasHead {
		return nil, nil
	}
	head, ok := result.Head.(RecordHead)
	if !ok {
		return nil, stateInvalidError("$", "HEAD_SCOPE_MISMATCH")
	}
	return &RecordCurrent{
		Head:               head,
		Desired:            result.Desired,
		ActiveMaterialized: result.Materialized,
	}, nil
}

// ReadRecordDefinition 读取 `records/<name>/record.json`。
//
// Record 不存在返回 (nil, nil)。定义与路径交叉校验：目录名、sessionId、name 必须互相对应，避免把
// 别的 Session/Record 的子树当成当前目标。
func (s *Store) ReadRecordDefinition(sessionID, recordName string) (*RecordDefinition, error) {
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	sessionDirectory, err := s.sessionDirectory(sessionID)
	if err != nil {
		return nil, err
	}
	// 与 ReadRecordSnapshot 相同：祖先目录链必须逐级是真实目录。
	present, err := assertDirectoryChain(s.paths.SessionsRoot(), sessionDirectory,
		filepath.Dir(layout.ownerDirectory), layout.ownerDirectory)
	if err != nil || !present {
		return nil, err
	}
	data, err := storage.ReadPrivateFileLimited(layout.definitionPath, MaxRecordDefinitionBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, recordReadError("read-record", err)
	}
	definition, err := decodeRecordDefinition(data)
	if err != nil {
		return nil, err
	}
	if definition.SessionID != sessionID || definition.Name != recordName {
		return nil, stateInvalidError("$", "RECORD_IDENTITY_MISMATCH")
	}
	return &definition, nil
}

// currentSnapshot 是 readCurrent 的内部结果：HEAD 与它引用的内容。
type currentSnapshot struct {
	HasHead      bool
	Head         any
	HeadBytes    []byte
	Desired      Content
	Materialized *Content
}

// readCurrent 读取一个 scope 的 HEAD 与引用内容。
//
// 读取顺序是“HEAD 字节 → 引用的 immutable 内容”。Value 快照可能恰好被合法退休（HEAD 推进后删除
// 旧快照）：只有 HEAD 字节已经变化才重读，HEAD 未变仍缺文件说明是悬空引用，报损坏而不是重试。
func (s *Store) readCurrent(scope Scope) (currentSnapshot, error) {
	paths, err := s.pathsFor(scope)
	if err != nil {
		return currentSnapshot{}, err
	}
	// 从 go-v1 根到 rules 目录逐层校验：任何一级被换成符号链接都会让读取落到别人的目录。
	present, err := assertDirectoryChain(s.paths.Root(), s.paths.SessionsRoot(),
		paths.ownerDirectory, paths.rulesDirectory)
	if err != nil || !present {
		return currentSnapshot{Desired: EmptyContent()}, err
	}
	for attempt := 0; attempt < headReadAttempts; attempt++ {
		data, err := storage.ReadPrivateFileLimited(paths.headFile, MaxHeadBytes)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// HEAD 缺失：只有旧 Session 合法。Record 缺失说明 Record 未创建，由调用方判定。
				if scope.IsRecord() {
					return currentSnapshot{}, nil
				}
				return currentSnapshot{Desired: EmptyContent()}, nil
			}
			return currentSnapshot{}, configReadError("read-head", err)
		}
		snapshot, err := s.readHeadReferences(scope, paths, data)
		if err == nil {
			return snapshot, nil
		}
		if !isMissingSnapshotError(err) {
			return currentSnapshot{}, err
		}
		after, readErr := storage.ReadPrivateFileLimited(paths.headFile, MaxHeadBytes)
		if readErr != nil {
			if errors.Is(readErr, fs.ErrNotExist) {
				return currentSnapshot{}, err
			}
			return currentSnapshot{}, configReadError("read-head", readErr)
		}
		if bytes.Equal(after, data) {
			return currentSnapshot{}, err
		}
	}
	return currentSnapshot{}, snapshotUnstableError()
}

// readHeadReferences 解析 HEAD 并读取它引用的 Rules/Values 内容。
func (s *Store) readHeadReferences(scope Scope, paths ownerPaths, data []byte) (currentSnapshot, error) {
	var (
		desiredRevision ContentRevision
		materialized    *ContentRevision
		head            any
	)
	if scope.IsRecord() {
		parsed, err := decodeRecordHead(data)
		if err != nil {
			return currentSnapshot{}, err
		}
		desiredRevision = parsed.Desired
		if parsed.ActiveRound != nil {
			materialized = parsed.ActiveRound.Materialized
		}
		head = parsed
	} else {
		parsed, err := decodeSessionHead(data)
		if err != nil {
			return currentSnapshot{}, err
		}
		desiredRevision = parsed.Desired
		materialized = parsed.Materialized
		head = parsed
	}
	desired, err := s.readContent(paths, desiredRevision)
	if err != nil {
		return currentSnapshot{}, err
	}
	snapshot := currentSnapshot{HasHead: true, Head: head, HeadBytes: data, Desired: desired}
	if materialized != nil {
		content, err := s.readContent(paths, *materialized)
		if err != nil {
			return currentSnapshot{}, err
		}
		snapshot.Materialized = &content
	}
	return snapshot, nil
}

// readContent 读取一个组合对应的 immutable Rules/Values 内容。
func (s *Store) readContent(paths ownerPaths, revision ContentRevision) (Content, error) {
	rulesContent, err := s.readRules(paths, revision.RulesRevision)
	if err != nil {
		return Content{}, err
	}
	valuesContent, err := s.readValues(paths, revision.ValuesRevision)
	if err != nil {
		return Content{}, err
	}
	return Content{
		RulesRevision:  revision.RulesRevision,
		Rules:          rulesContent,
		ValuesRevision: revision.ValuesRevision,
		Values:         valuesContent,
	}, nil
}

// readRules 读取指定编号的 Rule revision。
func (s *Store) readRules(paths ownerPaths, revision int) (rules.Set, error) {
	path, err := paths.revisionFile(revision)
	if err != nil {
		return rules.Set{}, err
	}
	present, err := assertDirectoryChain(paths.revisionsDir)
	if err != nil {
		return rules.Set{}, err
	}
	if !present {
		return rules.Set{}, missingReferenceError("HEAD_DESIRED_REVISION_MISSING")
	}
	data, err := storage.ReadPrivateFileLimited(path, MaxRuleRevisionBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return rules.Set{}, missingReferenceError("HEAD_DESIRED_REVISION_MISSING")
		}
		return rules.Set{}, configReadError("read-revision", err)
	}
	parsed, err := decodeRuleRevision(data)
	if err != nil {
		return rules.Set{}, err
	}
	if parsed.Revision != revision {
		return rules.Set{}, stateInvalidError("$.revision", "REVISION_PATH_MISMATCH")
	}
	return rules.Set{Rules: parsed.Rules, LastSequence: parsed.LastSequence}, nil
}

// readValues 读取指定编号的 Value 快照。
func (s *Store) readValues(paths ownerPaths, revision int) (values.Set, error) {
	path, err := paths.snapshotFile(revision)
	if err != nil {
		return values.Set{}, err
	}
	present, err := assertDirectoryChain(paths.snapshotsDir)
	if err != nil {
		return values.Set{}, err
	}
	if !present {
		return values.Set{}, missingReferenceError("HEAD_DESIRED_VALUE_SNAPSHOT_MISSING")
	}
	data, err := storage.ReadPrivateFileLimited(path, MaxValueSnapshotBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return values.Set{}, missingReferenceError("HEAD_DESIRED_VALUE_SNAPSHOT_MISSING")
		}
		return values.Set{}, configReadError("read-value-snapshot", err)
	}
	snapshot, err := decodeValueSnapshot(data)
	if err != nil {
		return values.Set{}, err
	}
	if snapshot.Revision != revision {
		return values.Set{}, stateInvalidError("$.revision", "SNAPSHOT_PATH_MISMATCH")
	}
	return snapshot.Set()
}

// missingReferenceError 表示 HEAD 引用的 immutable 文件不存在。
//
// 它是可以重试的情形（快照可能刚被合法退休），所以使用独立错误值让 readCurrent 决定是否重读 HEAD。
func missingReferenceError(reason string) error {
	return &missingReference{reason: reason}
}

// missingReference 是 missingReferenceError 的错误类型。
type missingReference struct {
	reason string
}

// Error 返回稳定说明。
func (e *missingReference) Error() string {
	return "config store: HEAD reference is missing (" + e.reason + ")"
}

// isMissingSnapshotError 判断错误是否属于“引用刚被退休”。
func isMissingSnapshotError(err error) bool {
	var missing *missingReference
	return errors.As(err, &missing)
}

// configReadError 把读取失败折算成稳定错误。
func configReadError(operation string, err error) error {
	var missing *missingReference
	if errors.As(err, &missing) {
		return stateInvalidError("$", missing.reason)
	}
	return stateIOError(operation, storage.ReasonOf(err))
}

// recordReadError 把 record.json 读取失败折算成稳定错误。
func recordReadError(operation string, err error) error {
	if storage.ReasonOf(err) == "FILE_TOO_LARGE" {
		return stateInvalidError("$", "RECORD_DEFINITION_TOO_LARGE")
	}
	return stateIOError(operation, storage.ReasonOf(err))
}

// RecordSnapshot 是一次 lock-free Record 读取的一致视图。
//
// Definition 与 Current 都来自同一次稳定窗口：读取前后 Record 目录的 (dev, ino) 必须相同，否则
// 返回 RECORD_CHANGED。它不构成 Record 的第二份权威状态，只是两个 durable 文件的组合投影。
type RecordSnapshot struct {
	// Definition 是 record.json 的定义与计数器。
	Definition RecordDefinition
	// Current 是 Record Rule HEAD 及其引用的内容。
	Current RecordCurrent
}

// ReadRecordSnapshot 读取一个 Record 的定义与 Rule HEAD，并复核目录身份稳定。
//
// 读取是 lock-free 的（只读命令不获取 mutation 锁），因此必须自己挡住“读到一半 Record 被
// remove/recreate”的竞态：docs/rules-values-record.md §8 要求读取前后对同一目录做非符号链接 lstat 并比较
// dev/ino；变化或无法证明稳定时返回 RECORD_CHANGED，而不是拼装新旧混合的视图。
//
// Record 不存在返回 (nil, nil)：调用方据此返回 RECORD_NOT_FOUND。
func (s *Store) ReadRecordSnapshot(sessionID, recordName string) (*RecordSnapshot, error) {
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	sessionDirectory, err := s.sessionDirectory(sessionID)
	if err != nil {
		return nil, err
	}
	// 逐级校验到 Record 目录：`records/` 这一级也必须是非符号链接的真实目录，否则按路径读取会穿到
	// 别人的目录里，而 dev/ino 复核只比较最终目录项，发现不了祖先被替换。
	present, err := assertDirectoryChain(s.paths.SessionsRoot(), sessionDirectory,
		filepath.Dir(layout.ownerDirectory), layout.ownerDirectory)
	if err != nil || !present {
		return nil, err
	}
	before, err := storage.LstatIfPresent(layout.ownerDirectory)
	if err != nil {
		return nil, stateIOError("read-record", storage.ReasonOf(err))
	}
	if before == nil {
		// 目录在本进程读取前已被删除：与“本来不存在”同义，按 missing 处理。
		return nil, nil
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.IsDir() {
		return nil, stateInvalidError("$", "RECORD_DIRECTORY_NOT_REAL")
	}
	devBefore, inoBefore, okBefore := storage.FileIdentity(before)
	definition, err := s.ReadRecordDefinition(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	if definition == nil {
		// record.json 缺失的目录不是可读的 Record：创建/删除的中间态不向外投影成半个定义。
		return nil, nil
	}
	current, err := s.ReadRecordCurrent(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, stateInvalidError("$", "RECORD_HEAD_MISSING")
	}
	if s.beforeRecordIdentityRecheck != nil {
		s.beforeRecordIdentityRecheck(sessionID, recordName)
	}
	after, err := storage.LstatIfPresent(layout.ownerDirectory)
	if err != nil {
		return nil, stateIOError("read-record", storage.ReasonOf(err))
	}
	if after == nil {
		return nil, recordChangedError(recordName)
	}
	devAfter, inoAfter, okAfter := storage.FileIdentity(after)
	if !okBefore || !okAfter || devBefore != devAfter || inoBefore != inoAfter {
		return nil, recordChangedError(recordName)
	}
	return &RecordSnapshot{Definition: *definition, Current: *current}, nil
}

// ListRecordNames 按 name 升序返回一个 Session 的全部 Record 名。
//
// 它只读目录名，不读 Record 内容：list 的每一项仍要走 ReadRecordSnapshot，才能保证 item 内部的
// definition/HEAD 属于同一个稳定窗口。`records/` 不存在表示还没有 Record（不是损坏）。
//
// 点号开头的条目是删除事务的 quarantine 目录，必须忽略（删除 commit 后 name 可立即复用）；其他
// 不合文法的条目说明目录被外部写过，fail closed 而不是跳过。
func (s *Store) ListRecordNames(sessionID string) ([]string, error) {
	sessionDirectory, err := s.sessionDirectory(sessionID)
	if err != nil {
		return nil, err
	}
	present, err := assertDirectoryChain(sessionDirectory)
	if err != nil || !present {
		return nil, err
	}
	recordsDirectory, err := directChild(sessionDirectory, recordsDirectoryName)
	if err != nil {
		return nil, err
	}
	info, err := storage.LstatIfPresent(recordsDirectory)
	if err != nil {
		return nil, stateIOError("list-records", storage.ReasonOf(err))
	}
	if info == nil {
		return nil, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, stateInvalidError("$", "RECORDS_DIRECTORY_NOT_REAL")
	}
	entries, err := os.ReadDir(recordsDirectory)
	if err != nil {
		return nil, stateIOError("list-records", storage.ReasonOf(err))
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		recordName := entry.Name()
		if strings.HasPrefix(recordName, ".") {
			continue
		}
		if !name.ValidRecordName(recordName) {
			return nil, stateInvalidError("$", "RECORD_ENTRY_INVALID")
		}
		child, err := directChild(recordsDirectory, recordName)
		if err != nil {
			return nil, err
		}
		entryInfo, err := storage.LstatIfPresent(child)
		if err != nil {
			return nil, stateIOError("list-records", storage.ReasonOf(err))
		}
		if entryInfo == nil {
			// 枚举后被删除：本次结果不含它即可，下一次读取自然消失。
			continue
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 || !entryInfo.IsDir() {
			return nil, stateInvalidError("$", "RECORD_ENTRY_INVALID")
		}
		names = append(names, recordName)
	}
	sort.Strings(names)
	return names, nil
}
