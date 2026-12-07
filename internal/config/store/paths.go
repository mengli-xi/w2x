package store

import (
	"path/filepath"
	"strconv"

	"w2x/internal/config/name"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// 固定文件名与目录名。
//
// 配置布局见 docs/config-state.md §2：`rules/head.json`
// 是唯一可变 pointer，revision/snapshot 以 canonical 十进制编号命名，`record.json` 位于 Record
// 子树根部。
const (
	rulesDirectoryName     = "rules"
	headFileName           = "head.json"
	revisionsDirectoryName = "revisions"
	valuesDirectoryName    = "values"
	snapshotsDirectoryName = "snapshots"
	recordsDirectoryName   = "records"
	recordFileName         = "record.json"
)

// SessionConfigDirectoryNames 是 Session 状态目录下属于配置层的固定子目录名。
//
// kill 的 state 目录校验与配置删除批次共用这份定义：只允许这些 basename 与 session.json 同时存在，
// 其他内容仍然 fail closed。
func SessionConfigDirectoryNames() []string {
	return []string{rulesDirectoryName, valuesDirectoryName, recordsDirectoryName}
}

// Scope 定位一份 Rules/Values 归属。
//
// recordName 为空表示 Session scope；非空表示该 Session 下的 Record scope。动态段在构造时校验，
// 因此后续路径拼接不会出现半合法状态。
type Scope struct {
	sessionID  string
	recordName string
}

// SessionScope 返回 Session scope。
func SessionScope(sessionID string) (Scope, error) {
	if !session.ValidSessionID(sessionID) {
		return Scope{}, stateInvalidError("$", "SESSION_ID_INVALID")
	}
	return Scope{sessionID: sessionID}, nil
}

// RecordScope 返回 Record scope。
func RecordScope(sessionID, recordName string) (Scope, error) {
	if !session.ValidSessionID(sessionID) {
		return Scope{}, stateInvalidError("$", "SESSION_ID_INVALID")
	}
	if !name.ValidRecordName(recordName) {
		return Scope{}, stateInvalidError("$", "RECORD_NAME_INVALID")
	}
	return Scope{sessionID: sessionID, recordName: recordName}, nil
}

// SessionID 返回所属 Session 的 UUID。
func (s Scope) SessionID() string { return s.sessionID }

// RecordName 返回 Record name；Session scope 为空串。
func (s Scope) RecordName() string { return s.recordName }

// IsRecord 判断该 scope 是否属于 Record。
func (s Scope) IsRecord() bool { return s.recordName != "" }

// ownerPaths 是一个 scope 的完整 owned 路径视图。
type ownerPaths struct {
	sessionID string
	// ownerDirectory 是直接持有 rules/values 的目录（Session 目录或 Record 目录）。
	ownerDirectory string
	rulesDirectory string
	headFile       string
	revisionsDir   string
	valuesDir      string
	snapshotsDir   string
}

// revisionFile 返回指定编号的 Rule revision 文件路径。
func (p ownerPaths) revisionFile(revision int) (string, error) {
	name := revisionName(revision)
	if name == "" {
		return "", stateInvalidError("$.revision", "REVISION_INVALID")
	}
	return directChild(p.revisionsDir, name+".json")
}

// snapshotFile 返回指定编号的 Value 快照文件路径。
func (p ownerPaths) snapshotFile(revision int) (string, error) {
	name := revisionName(revision)
	if name == "" {
		return "", stateInvalidError("$.revision", "REVISION_INVALID")
	}
	return directChild(p.snapshotsDir, name+".json")
}

// pathsFor 解析 scope 的 owned 路径；每一级动态段都先做语法校验。
func (s *Store) pathsFor(scope Scope) (ownerPaths, error) {
	if !session.ValidSessionID(scope.sessionID) {
		return ownerPaths{}, stateInvalidError("$.sessionId", "SESSION_ID_INVALID")
	}
	root := s.paths.SessionsRoot()
	sessionDirectory, err := directChild(root, scope.sessionID)
	if err != nil {
		return ownerPaths{}, err
	}
	owner := sessionDirectory
	if scope.IsRecord() {
		if !name.ValidRecordName(scope.recordName) {
			return ownerPaths{}, stateInvalidError("$.recordName", "RECORD_NAME_INVALID")
		}
		recordsDirectory, err := directChild(sessionDirectory, recordsDirectoryName)
		if err != nil {
			return ownerPaths{}, err
		}
		owner, err = directChild(recordsDirectory, scope.recordName)
		if err != nil {
			return ownerPaths{}, err
		}
	}
	rulesDirectory, err := directChild(owner, rulesDirectoryName)
	if err != nil {
		return ownerPaths{}, err
	}
	headFile, err := directChild(rulesDirectory, headFileName)
	if err != nil {
		return ownerPaths{}, err
	}
	revisionsDir, err := directChild(rulesDirectory, revisionsDirectoryName)
	if err != nil {
		return ownerPaths{}, err
	}
	valuesDir, err := directChild(owner, valuesDirectoryName)
	if err != nil {
		return ownerPaths{}, err
	}
	snapshotsDir, err := directChild(valuesDir, snapshotsDirectoryName)
	if err != nil {
		return ownerPaths{}, err
	}
	return ownerPaths{
		sessionID:      scope.sessionID,
		ownerDirectory: owner,
		rulesDirectory: rulesDirectory,
		headFile:       headFile,
		revisionsDir:   revisionsDir,
		valuesDir:      valuesDir,
		snapshotsDir:   snapshotsDir,
	}, nil
}

// sessionDirectory 返回 `sessions/<uuid>`。
func (s *Store) sessionDirectory(sessionID string) (string, error) {
	if !session.ValidSessionID(sessionID) {
		return "", stateInvalidError("$.sessionId", "SESSION_ID_INVALID")
	}
	return directChild(s.paths.SessionsRoot(), sessionID)
}

// recordLayout 返回 Record 子树中被本包使用的固定路径。
type recordLayout struct {
	ownerDirectory string
	definitionPath string
	paths          ownerPaths
}

// recordPaths 解析 Record 子树的路径。
func (s *Store) recordPaths(sessionID, recordName string) (recordLayout, error) {
	scope, err := RecordScope(sessionID, recordName)
	if err != nil {
		return recordLayout{}, err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return recordLayout{}, err
	}
	definition, err := directChild(paths.ownerDirectory, recordFileName)
	if err != nil {
		return recordLayout{}, err
	}
	return recordLayout{ownerDirectory: paths.ownerDirectory, definitionPath: definition, paths: paths}, nil
}

// directChild 只接受 parent 的直接子路径，拒绝分隔符与 `..` 拼接。
//
// 与 internal/storage 的实现保持同一判据：动态段只能来自已校验的 UUID/Record name/十进制编号，
// 不允许调用方拼出跨目录路径。
func directChild(parent, base string) (string, error) {
	if base == "" || base == "." || base == ".." || filepath.IsAbs(base) {
		return "", stateInvalidError("$", "PATH_SEGMENT_INVALID")
	}
	candidate := filepath.Join(parent, base)
	if filepath.Dir(candidate) != filepath.Clean(parent) || filepath.Base(candidate) != base {
		return "", stateInvalidError("$", "PATH_SEGMENT_INVALID")
	}
	return candidate, nil
}

// revisionName 把非负 revision 渲染成 canonical 十进制文件名（无前导零）。
//
// 负数或无法表达的值返回空串：revision 编号是路径的一部分，任何“猜一个编号”的行为都会让 orphan
// 清理指向别的文件。
func revisionName(revision int) string {
	if revision < 0 {
		return ""
	}
	return strconv.Itoa(revision)
}

// ensureOwnerLayout 创建并校验 owned 目录链。
//
// 每一级都必须是真实目录（非符号链接）：从 go-v1 根到 rules/revisions 与 values/snapshots 的链条
// 任何一级被替换成链接都会让后续写入落到别人的目录里。
func (s *Store) ensureOwnerLayout(paths ownerPaths) error {
	if err := s.paths.EnsureRoot(); err != nil {
		return stateIOError("ensure-layout", storage.ReasonOf(err))
	}
	sessionsRoot := s.paths.SessionsRoot()
	if err := storage.EnsurePrivateChildDirectory(sessionsRoot); err != nil {
		return stateIOError("ensure-layout", storage.ReasonOf(err))
	}
	for _, directory := range []string{
		paths.ownerDirectory,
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

// assertDirectoryChain 只读校验 owned 目录链的每一级都是真实目录。
//
// 缺失返回 (false, nil)：调用方据此区分“还没有配置”和“配置目录不安全”。非目录、符号链接或读取
// 失败都 fail closed。
func assertDirectoryChain(directories ...string) (bool, error) {
	for _, directory := range directories {
		info, err := storage.LstatIfPresent(directory)
		if err != nil {
			return false, stateIOError("stat", storage.ReasonOf(err))
		}
		if info == nil {
			return false, nil
		}
		if _, err := storage.AssertDirectory(directory, "CONFIG_DIRECTORY_NOT_REAL"); err != nil {
			return false, stateIOError("stat", storage.ReasonOf(err))
		}
	}
	return true, nil
}
