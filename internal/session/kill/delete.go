package kill

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"w2x/internal/config/store"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
	"w2x/internal/storage"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// removalKind 是一次安全删除的结论。
type removalKind int

const (
	// removalAbsent 表示路径本来就不存在。
	removalAbsent removalKind = iota
	// removalDeleted 表示已确认删除。
	removalDeleted
	// removalUnsafe 表示路径不满足 ownership/path 校验，什么都没删。
	removalUnsafe
	// removalFailed 表示删除过程中发生 I/O/结构错误。
	removalFailed
)

// deletion 是一次安全删除的完整结论。
type deletion struct {
	// Kind 是结论种类。
	Kind removalKind
	// Reason 是稳定原因码（Kind 非 deleted/absent 时有效）。
	Reason string
}

// resourceStatus 把删除结论投影成回执状态。
func (d deletion) resourceStatus() killstore.ResourceStatus {
	switch d.Kind {
	case removalAbsent:
		return killstore.StatusAbsent
	case removalDeleted:
		return killstore.StatusDeleted
	default:
		return killstore.StatusPending
	}
}

// verifyStorageOwnership 只校验 storage 目录的归属，不做删除。
//
// 归属条件（不信任持久化路径字符串）：
//   - logicalStorage 必须是 `w2x-go1-<本 Session UUID>-<32 hex>`；
//   - basename 必须等于 encodeURIComponent(logicalStorage)，因此也包含本 Session UUID；
//   - 父目录必须是 state 冻结的 customDirsRoot，且它是真实目录（非符号链接）；
//   - 目标本身（若存在）必须是非符号链接目录。
//
// 结论：removalUnsafe 表示派生/类型不安全；removalDeleted 表示存在且已证明归属；removalAbsent
// 表示不存在（含 customDirsRoot 整个不存在）；removalFailed 表示无法判定。
func verifyStorageOwnership(sessionID string, value session.ManagedStorage) deletion {
	expectedName := plan.EncodeURIComponent(value.LogicalStorage)
	if expectedName == "" || !strings.HasPrefix(value.LogicalStorage, plan.StoragePrefix+sessionID+"-") {
		return deletion{Kind: removalUnsafe, Reason: "STORAGE_IDENTITY_MISMATCH"}
	}
	if !filepath.IsAbs(value.StorageDir) || filepath.Clean(value.StorageDir) != value.StorageDir {
		return deletion{Kind: removalUnsafe, Reason: "STORAGE_PATH_NOT_CANONICAL"}
	}
	if filepath.Base(value.StorageDir) != expectedName {
		return deletion{Kind: removalUnsafe, Reason: "STORAGE_BASENAME_MISMATCH"}
	}
	if !filepath.IsAbs(value.CustomDirsRoot) || filepath.Clean(value.CustomDirsRoot) != value.CustomDirsRoot {
		return deletion{Kind: removalUnsafe, Reason: "STORAGE_ROOT_NOT_CANONICAL"}
	}
	if filepath.Dir(value.StorageDir) != value.CustomDirsRoot {
		return deletion{Kind: removalUnsafe, Reason: "STORAGE_PARENT_MISMATCH"}
	}
	if _, err := storage.AssertDirectory(value.CustomDirsRoot, "STORAGE_ROOT_NOT_DIRECTORY"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Whistle data root 整个不存在：storage 目录必然也不存在。
			return deletion{Kind: removalAbsent}
		}
		return deletion{Kind: removalUnsafe, Reason: storage.ReasonOf(err)}
	}
	targetInfo, err := storage.LstatIfPresent(value.StorageDir)
	if err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	if targetInfo == nil {
		return deletion{Kind: removalAbsent}
	}
	if targetInfo.Mode()&os.ModeSymlink != 0 || !targetInfo.IsDir() {
		return deletion{Kind: removalUnsafe, Reason: "STORAGE_NOT_DIRECTORY"}
	}
	return deletion{Kind: removalDeleted}
}

// deleteStorage 删除本 Session 的 Whistle storage 目录。
//
// 只有 verifyStorageOwnership 通过后才删除：Whistle 的 custom_dirs 下同时存在其他 Session 与用户
// 自己的 storage，任何“看起来像”的目录都不能删。
func deleteStorage(sessionID string, value session.ManagedStorage) deletion {
	verdict := verifyStorageOwnership(sessionID, value)
	if verdict.Kind != removalDeleted {
		return verdict
	}
	if err := storage.RemoveOwnedDirectory(value.StorageDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return deletion{Kind: removalAbsent}
		}
		var unsafeErr *storage.UnsafeEntryError
		if errors.As(err, &unsafeErr) {
			return deletion{Kind: removalUnsafe, Reason: unsafeErr.Reason}
		}
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	return deletion{Kind: removalDeleted}
}

// runtimeArtifacts 返回本 target 的精确 runtime 文件列表。
//
// 每个文件都是 per-incarnation 的临时 artifact（generated config、canonical Starting metadata、
// error file）；它们共享 runtime/ 目录，因此只能按精确路径删除，绝不删除整个 runtime 目录。
func runtimeArtifacts(paths storage.Paths, candidateID string, files []string) []string {
	unique := map[string]struct{}{}
	result := []string{}
	if candidateID != "" {
		config := plan.ConfigPathFor(paths, candidateID)
		unique[config] = struct{}{}
		result = append(result, config)
	}
	for _, file := range files {
		if file == "" {
			continue
		}
		if _, seen := unique[file]; seen {
			continue
		}
		unique[file] = struct{}{}
		result = append(result, file)
	}
	return result
}

// deleteRuntime 删除本 incarnation 的 runtime artifacts。
//
// 每个路径都必须位于 runtime 根之下（containment）、是非符号链接普通文件或本来不存在；任何越界/
// 符号链接都会让整个批次失败，避免被改写的 state 变成任意删除授权。
func deleteRuntime(paths storage.Paths, files []string) (killstore.ResourceStatus, string) {
	if len(files) == 0 {
		return killstore.StatusAbsent, ""
	}
	runtimeRoot := filepath.Clean(paths.RuntimeRoot())
	removed := false
	for _, file := range files {
		if !within(runtimeRoot, file) {
			return killstore.StatusPending, "RUNTIME_PATH_OUTSIDE_ROOT"
		}
	}
	for _, removal := range proc.RemoveOwnedFiles(files...) {
		switch removal.Status {
		case proc.RemovalAbsent:
		case proc.RemovalRemoved:
			removed = true
		default:
			return killstore.StatusPending, removal.Reason
		}
	}
	if removed {
		return killstore.StatusDeleted, ""
	}
	return killstore.StatusAbsent, ""
}

// deleteObservers 删除本 Session 的观察者状态目录（`runtime/observers/<uuid>/`）。
//
// ADR 0019 R33 把观察命令的运行期状态文件归入 runtime 批次：它们是 per-process 的临时 artifact，
// 目录名由 Session UUID 派生，不需要回执记录文件清单。安全规则与 deleteRuntime 一致：路径必须在
// runtime 根之下、本身是非符号链接目录；内容由 storage.RemoveOwnedDirectory 逐层校验类型与条目上限
// （符号链接、非普通文件、条目过多都 fail closed），绝不 `rm -rf` 一个“看起来像观察者目录”的路径。
//
// kill 不等活着的观察者，也不给它们发信号：它们之后会因为 Session state 消失而自行失败（ADR 0019
// R29/R33），本函数只清理它们留下的证据。
func deleteObservers(paths storage.Paths, sessionID string) (killstore.ResourceStatus, string) {
	runtimeRoot := filepath.Clean(paths.RuntimeRoot())
	directory, err := paths.ObserversDirectory(sessionID)
	if err != nil {
		return killstore.StatusPending, "RUNTIME_OBSERVERS_PATH_INVALID"
	}
	if !within(runtimeRoot, directory) {
		return killstore.StatusPending, "RUNTIME_OBSERVERS_PATH_OUTSIDE_ROOT"
	}
	info, err := storage.LstatIfPresent(directory)
	if err != nil {
		return killstore.StatusPending, "RUNTIME_OBSERVERS_INSPECT_FAILED"
	}
	if info == nil {
		return killstore.StatusAbsent, ""
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return killstore.StatusPending, "RUNTIME_OBSERVERS_NOT_DIRECTORY"
	}
	if err := storage.RemoveOwnedDirectory(directory); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return killstore.StatusAbsent, ""
		}
		var unsafeErr *storage.UnsafeEntryError
		if errors.As(err, &unsafeErr) {
			return killstore.StatusPending, "RUNTIME_OBSERVERS_" + unsafeErr.Reason
		}
		return killstore.StatusPending, "RUNTIME_OBSERVERS_DELETE_FAILED"
	}
	return killstore.StatusDeleted, ""
}

// deleteOperations 删除本 Session 的 operations 记账目录。
//
// go-v1 的 operations/ 是 w2x owned 根；本 Session 的条目 basename 必须恰好是 UUID。目录必须是非
// 符号链接目录，内容受 storage.RemoveOwnedDirectory 的层数/条目/类型上限约束。
func deleteOperations(paths storage.Paths, sessionID string) deletion {
	root := filepath.Clean(paths.OperationsRoot())
	target := filepath.Join(root, sessionID)
	if filepath.Dir(target) != root || filepath.Base(target) != sessionID {
		return deletion{Kind: removalUnsafe, Reason: "OPERATIONS_PATH_MISMATCH"}
	}
	info, err := storage.LstatIfPresent(target)
	if err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	if info == nil {
		return deletion{Kind: removalAbsent}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return deletion{Kind: removalUnsafe, Reason: "OPERATIONS_NOT_DIRECTORY"}
	}
	if err := storage.RemoveOwnedDirectory(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return deletion{Kind: removalAbsent}
		}
		var unsafeErr *storage.UnsafeEntryError
		if errors.As(err, &unsafeErr) {
			return deletion{Kind: removalUnsafe, Reason: unsafeErr.Reason}
		}
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	return deletion{Kind: removalDeleted}
}

// deleteDiagnosticsDirectory 删除 `sessions/<uuid>/diagnostics`。
//
// 诊断目录是 Session 的已知内容，但仍按 owned 目录规则删除：本身必须是非符号链接目录，内容由
// storage.RemoveOwnedDirectory 逐层校验类型与条目上限（符号链接、非普通文件、条目过多都 fail
// closed）。不存在视为成功——诊断可能从未写过。父目录由紧随其后的 state unlink 屏障统一同步。
//
// 它与 Session 目录的“未知内容 fail closed”不冲突：只有这一个固定 basename 被登记为已知内容，
// 其他任何条目仍然让整个 state 批次失败。
func deleteDiagnosticsDirectory(directory string) deletion {
	info, err := storage.LstatIfPresent(directory)
	if err != nil {
		return deletion{Kind: removalFailed, Reason: "DIAGNOSTICS_INSPECT_FAILED"}
	}
	if info == nil {
		return deletion{Kind: removalAbsent}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return deletion{Kind: removalUnsafe, Reason: "DIAGNOSTICS_NOT_DIRECTORY"}
	}
	if err := storage.RemoveOwnedDirectoryDeferredSync(directory); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return deletion{Kind: removalAbsent}
		}
		var unsafeErr *storage.UnsafeEntryError
		if errors.As(err, &unsafeErr) {
			return deletion{Kind: removalUnsafe, Reason: "DIAGNOSTICS_" + unsafeErr.Reason}
		}
		return deletion{Kind: removalFailed, Reason: "DIAGNOSTICS_DELETE_FAILED"}
	}
	return deletion{Kind: removalDeleted}
}

// verifyStateDirectory 校验 state 目录只包含 canonical session.json、已知配置子目录与 diagnostics。
//
// 契约要求这里 fail closed 而不是递归删除未知内容：出现未登记的条目标明本包之外的写者已经写入，
// 此时“删光了就算成功”会把未审查的数据一起带走。rules/values/records 由 config 批次删除，因此它们
// 在本批次只剩“已被删掉”或“删除失败需要 fail visible”两种可能，绝不能在这里顺带删。
//
// diagnostics/ 是 Session 目录的已知内容（ADR 0020 R36）：它随 Session 生命周期存在，由本批次
// 单独按 owned 目录规则删除，不属于未知内容。
func verifyStateDirectory(directory, stateFileName string) deletion {
	info, err := storage.LstatIfPresent(directory)
	if err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	if info == nil {
		return deletion{Kind: removalAbsent}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return deletion{Kind: removalUnsafe, Reason: "STATE_NOT_DIRECTORY"}
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	allowed := map[string]struct{}{stateFileName: {}, storage.SessionDiagnosticsDirectoryName(): {}}
	for _, base := range store.SessionConfigDirectoryNames() {
		allowed[base] = struct{}{}
	}
	for _, entry := range entries {
		if _, ok := allowed[entry.Name()]; !ok {
			return deletion{Kind: removalUnsafe, Reason: "STATE_DIRECTORY_HAS_UNEXPECTED_CONTENT"}
		}
	}
	if len(entries) == 0 {
		return deletion{Kind: removalAbsent}
	}
	return deletion{Kind: removalDeleted}
}

// deleteStateDirectory 删除 diagnostics、session.json 与其空目录。
//
// 顺序固定：删 diagnostics → unlink session.json → fsync 目录 → rmdir → fsync sessions 父目录。
// 中间崩溃只会留下“diagnostics 还在”“空目录”或“state 仍在”，三者都能由下一次 kill 的同一批次继续，
// 不会重新创建已删除资源。diagnostics 必须先删：否则 rmdir 会因非空失败，把一次正常 kill 变成
// SESSION_KILL_INCOMPLETE。
func deleteStateDirectory(statePath string) deletion {
	if !filepath.IsAbs(statePath) || filepath.Clean(statePath) != statePath {
		return deletion{Kind: removalUnsafe, Reason: "STATE_PATH_NOT_CANONICAL"}
	}
	directory := filepath.Dir(statePath)
	stateFileName := filepath.Base(statePath)
	if stateFileName != "session.json" {
		return deletion{Kind: removalUnsafe, Reason: "STATE_FILE_NAME_MISMATCH"}
	}
	verified := verifyStateDirectory(directory, stateFileName)
	switch verified.Kind {
	case removalUnsafe, removalFailed:
		return verified
	case removalDeleted:
		// 已登记的内容只有 diagnostics 需要在这里删除；符号链接、非普通文件或条目过多都 fail closed，
		// 不把“Session 目录已通过校验”当成对任意内容的递归删除授权。
		diagnostics := filepath.Join(directory, storage.SessionDiagnosticsDirectoryName())
		if removal := deleteDiagnosticsDirectory(diagnostics); removal.Kind != removalAbsent && removal.Kind != removalDeleted {
			return removal
		}
	case removalAbsent:
		// 目录可能仍在但已空（上一次崩溃在 unlink 与 rmdir 之间）：仍然要收尾空目录与父目录 fsync，
		// 否则 sessions/<uuid> 会永久残留。
		if _, err := storage.LstatIfPresent(directory); err != nil {
			return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
		}
		if err := os.Remove(directory); err != nil && !errors.Is(err, os.ErrNotExist) {
			return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
		}
		if err := storage.SyncDirectory(filepath.Dir(directory)); err != nil {
			return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
		}
		return verified
	}
	info, err := storage.LstatIfPresent(statePath)
	if err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	if info != nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return deletion{Kind: removalUnsafe, Reason: "STATE_FILE_NOT_REGULAR"}
		}
		if err := os.Remove(statePath); err != nil {
			return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
		}
	}
	if err := storage.SyncDirectory(directory); err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	if err := os.Remove(directory); err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	if err := storage.SyncDirectory(filepath.Dir(directory)); err != nil {
		return deletion{Kind: removalFailed, Reason: storage.ReasonOf(err)}
	}
	return deletion{Kind: removalDeleted}
}

// within 判断 path 是否是 root 的严格子路径。
//
// 只做词法比较：调用方随后还会用 lstat 拒绝符号链接，因此不需要额外的 realpath 解析；把 root
// 本身也排除，避免误把整个 runtime 目录当成本次 artifact。
func within(root, path string) bool {
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(path)
	if cleanPath == cleanRoot {
		return false
	}
	prefix := cleanRoot + string(filepath.Separator)
	return strings.HasPrefix(cleanPath, prefix)
}
