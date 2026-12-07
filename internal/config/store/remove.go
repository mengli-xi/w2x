package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 配置子树删除的容量上限。
//
// kill 必须能删除一个 Session 的全部配置，因此不能沿用 storage.RemoveOwnedDirectory 的 64 条/层上限
// （单 Session 允许 256 个 Record，单 Record 之后的 Round 数量上限更高）。这些上限只用来避免被改写
// 的状态把一次删除退化成对任意大树的无界递归：超过上限时 fail visible（返回 unsafe，kill 记
// incomplete），而不是放宽校验继续删。
const (
	// maxConfigDepth 是配置子树的允许深度。rules/revisions、records/<name>/rules/revisions 都在 7 层以内。
	maxConfigDepth = 8
	// maxConfigEntriesPerDirectory 是单层目录允许的条目数。
	maxConfigEntriesPerDirectory = 8192
	// maxConfigTotalEntries 是一次删除允许看到的条目总数。
	maxConfigTotalEntries = 100000
)

// ConfigRemoval 是一次配置子树删除的结论。
type ConfigRemoval struct {
	// Present 表示删除前至少存在一个配置目录。
	Present bool
	// Removed 表示至少删除了一个配置目录。
	Removed bool
}

// RemoveSessionConfig 删除 `sessions/<uuid>/{rules,values,records}`。
//
// 每个路径都重做 basename、containment 与非符号链接校验：只允许删除 Session 目录下这三个固定名字的
// 真实目录，未知内容留在原地由调用方 fail closed（kill 的 state 批次会因此失败，而不是被静默带走）。
// 它不获取锁：调用方必须已持有该 Session 的 mutation 锁。
func RemoveSessionConfig(paths storage.Paths, sessionID string) (ConfigRemoval, error) {
	if !session.ValidSessionID(sessionID) {
		return ConfigRemoval{}, stateInvalidError("$.sessionId", "SESSION_ID_INVALID")
	}
	sessionsRoot := filepath.Clean(paths.SessionsRoot())
	sessionDirectory, err := directChild(sessionsRoot, sessionID)
	if err != nil {
		return ConfigRemoval{}, err
	}
	sessionInfo, err := storage.LstatIfPresent(sessionDirectory)
	if err != nil {
		return ConfigRemoval{}, stateIOError("remove-config", storage.ReasonOf(err))
	}
	if sessionInfo == nil {
		return ConfigRemoval{}, nil
	}
	if sessionInfo.Mode()&os.ModeSymlink != 0 || !sessionInfo.IsDir() {
		// 中间路径是符号链接时，后面按 `filepath.Join` 得到的子路径会穿过链接落到别人的目录上；
		// 这种情况下任何删除都不是“本 Session 的配置”。
		return ConfigRemoval{}, &storage.UnsafeEntryError{Reason: "SESSION_DIRECTORY_NOT_REAL"}
	}
	result := ConfigRemoval{}
	for _, base := range SessionConfigDirectoryNames() {
		target, err := directChild(sessionDirectory, base)
		if err != nil {
			return result, err
		}
		present, err := removeConfigDirectory(target)
		if err != nil {
			return result, err
		}
		if present {
			result.Present = true
			result.Removed = true
		}
	}
	// 同一父目录的删除整批同步，必须先于 config 完成 checkpoint。即使本次均 absent，
	// 也要补齐上次删除后可能失败的屏障；不能据页缓存里的 ENOENT 跳过持久化。
	if err := storage.SyncDirectory(sessionDirectory); err != nil {
		return result, stateIOError("remove-config", storage.ReasonOf(err))
	}
	return result, nil
}

// removeConfigDirectory 删除一个已证明归属的配置目录。
//
// 目录不存在返回 (false, nil)：kill 需要把“本来就没有配置”表达成 absent 而不是失败。
func removeConfigDirectory(target string) (bool, error) {
	info, err := storage.LstatIfPresent(target)
	if err != nil {
		return false, stateIOError("remove-config", storage.ReasonOf(err))
	}
	if info == nil {
		return false, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return true, &storage.UnsafeEntryError{Reason: "CONFIG_ENTRY_NOT_DIRECTORY"}
	}
	counter := &configEntryCounter{}
	if err := removeConfigTree(target, 0, counter); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		var unsafeErr *storage.UnsafeEntryError
		if errors.As(err, &unsafeErr) {
			return true, err
		}
		return true, stateIOError("remove-config", storage.ReasonOf(err))
	}
	return true, nil
}

// configEntryCounter 记录一次删除已看到的条目数。
//
// 共享一个计数器（而不是每层独立）才能约束整棵子树的总规模；它只统计本次删除实际读到的条目，不做
// 目录扫描或提前规划。
type configEntryCounter struct {
	seen int
}

// removeConfigTree 递归删除一棵已校验为 owned 的配置子树。
func removeConfigTree(target string, depth int, counter *configEntryCounter) error {
	if depth > maxConfigDepth {
		return &storage.UnsafeEntryError{Reason: "CONFIG_TREE_TOO_DEEP"}
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	if len(entries) > maxConfigEntriesPerDirectory {
		return &storage.UnsafeEntryError{Reason: "CONFIG_DIRECTORY_TOO_LARGE"}
	}
	for _, entry := range entries {
		counter.seen++
		if counter.seen > maxConfigTotalEntries {
			return &storage.UnsafeEntryError{Reason: "CONFIG_TREE_TOO_LARGE"}
		}
		child := filepath.Join(target, entry.Name())
		info, err := os.Lstat(child)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			// 符号链接一律拒绝：删除链接本身无害，但它说明目录里有本包之外的写者，继续删就是在替
			// 未知内容做决定。
			return &storage.UnsafeEntryError{Reason: "CONFIG_TREE_SYMLINK"}
		case info.IsDir():
			if err := removeConfigTree(child, depth+1, counter); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := os.Remove(child); err != nil {
				return err
			}
		default:
			return &storage.UnsafeEntryError{Reason: "CONFIG_TREE_CONTENT_INVALID"}
		}
	}
	return os.Remove(target)
}

// RecordRemoval 是一次 Record 子树删除的结论。
type RecordRemoval struct {
	// Removed 表示子树已经通过 quarantine rename 进入不可见状态（name 可立即复用）。
	Removed bool
	// QuarantineCleanupComplete 表示 quarantine 目录里的内容也已删除干净。
	//
	// 为 false 时删除本身仍然成功：definition 已经不可见，残留的只是 `.remove-<token>` 目录，调用方
	// 应降级成 warning 而不是把已提交的删除报成失败。
	QuarantineCleanupComplete bool
}

// RemoveRecordDefinition 删除一个 Record 子树（definition、Rule revisions、Value 快照）。
//
// commit point 是把整个子树原子 rename 到同父目录的点号 quarantine：rename 成功后 name 立即可以
// 复用，不保留 tombstone、不做 part 删除。之后才用有界递归删除 quarantine，失败只影响
// QuarantineCleanupComplete。
//
// 它不检查 Round 历史、不获取锁：调用方必须已持有 Session mutation 锁，并按 Record/Round 状态
// 决定是否允许删除。Whistle 里的流量与 cache 完全不参与本事务。
func (s *Store) RemoveRecordDefinition(sessionID, recordName string, handle *lock.Handle) (RecordRemoval, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return RecordRemoval{}, err
	}
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return RecordRemoval{}, err
	}
	parent := filepath.Dir(layout.ownerDirectory)
	parentInfo, err := storage.LstatIfPresent(parent)
	if err != nil {
		return RecordRemoval{}, stateIOError("remove-record", storage.ReasonOf(err))
	}
	if parentInfo == nil {
		return RecordRemoval{}, nil
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		// `records/` 被换成链接时，rename 的目标也会落到链接指向的目录里。
		return RecordRemoval{}, stateInvalidError("$", "RECORDS_DIRECTORY_NOT_REAL")
	}
	info, err := storage.LstatIfPresent(layout.ownerDirectory)
	if err != nil {
		return RecordRemoval{}, stateIOError("remove-record", storage.ReasonOf(err))
	}
	if info == nil {
		return RecordRemoval{}, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		// 中间路径被换成链接时，继续按路径删除会作用到别人的目录上。
		return RecordRemoval{}, stateInvalidError("$", "RECORD_DIRECTORY_NOT_REAL")
	}
	token, err := randomHexToken()
	if err != nil {
		return RecordRemoval{}, stateIOError("remove-record", "RANDOM_FAILED")
	}
	quarantine, err := directChild(parent, ".remove-"+token)
	if err != nil {
		return RecordRemoval{}, err
	}
	if err := storage.RenameNoReplace(layout.ownerDirectory, quarantine); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// 另一个持有同一把锁的 writer 不可能同时删它；这里只把“已经不在了”当作已完成。
			return RecordRemoval{}, nil
		}
		return RecordRemoval{}, stateIOError("remove-record", storage.ReasonOf(err))
	}
	if err := storage.SyncDirectory(parent); err != nil {
		return RecordRemoval{Removed: true}, stateIOError("remove-record", storage.ReasonOf(err))
	}
	removal := RecordRemoval{Removed: true}
	counter := &configEntryCounter{}
	if err := removeConfigTree(quarantine, 0, counter); err != nil {
		// 已经不可见的子树删不掉只留下有界 quarantine；不把它升级成删除失败。
		return removal, nil
	}
	if err := storage.SyncDirectory(parent); err != nil {
		return removal, stateIOError("remove-record", storage.ReasonOf(err))
	}
	removal.QuarantineCleanupComplete = true
	return removal, nil
}

// randomHexToken 生成 16 字节随机 token，用于 quarantine 目录名。
func randomHexToken() (string, error) {
	var buffer [16]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer[:]), nil
}
