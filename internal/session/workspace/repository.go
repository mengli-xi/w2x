package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"w2x/internal/session"
	"w2x/internal/storage"
)

// 目录权限要求与 storage 私有目录一致（0700）。
const privateDirectoryMode = storage.PrivateDirectoryMode

var (
	// hashDirectoryPattern 是 workspaces/ 下唯一允许的子目录名。
	hashDirectoryPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// PathStatus 是 workspace 路径当前是否仍然存在。
type PathStatus string

const (
	// PathPresent 表示 realpath 仍能得到同一个 canonical 路径。
	PathPresent PathStatus = "present"
	// PathMissing 表示路径明确 ENOENT；只有这种情况才允许把 binding 当 orphan 清理。
	PathMissing PathStatus = "missing"
)

// Repository 是 forward binding 文件的读写入口。
//
// 它不做事务编排、不获取锁，也不在读取时修复任何东西：正常 attach/kill 只按 reverse index 的
// hash 直接读取对应目录，不枚举全部 workspace。只有 kill 的 bounded fallback 才使用
// ScanBySession。
type Repository struct {
	paths storage.Paths
}

// NewRepository 构造 binding 仓库。
func NewRepository(paths storage.Paths) (*Repository, error) {
	if paths.Root() == "" {
		return nil, errors.New("workspace: storage paths are required")
	}
	return &Repository{paths: paths}, nil
}

// BindingPath 返回某个 canonical workspace 的 binding 文件路径。
func (r *Repository) BindingPath(workspace Canonical) (string, error) {
	if err := workspace.Validate(); err != nil {
		return "", err
	}
	return r.paths.WorkspaceBindingFile(workspace.Hash)
}

// Read 读取 canonical workspace 的 forward binding。
//
// 返回 (nil, nil) 表示“这一层没有绑定”，包括 workspaces 根目录尚不存在；任何不安全条目
// （符号链接、宽权限目录、非普通文件、schema 不符、hash 不一致、超限）都返回稳定 corruption
// 错误，绝不降级成“没有绑定”。
func (r *Repository) Read(workspace Canonical) (*Binding, error) {
	if err := workspace.Validate(); err != nil {
		return nil, err
	}
	present, err := r.layoutReadable(workspace.Hash)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	path, err := r.paths.WorkspaceBindingFile(workspace.Hash)
	if err != nil {
		return nil, bindingCorruptError("binding-path")
	}
	data, err := storage.ReadPrivateFileLimited(path, MaxBindingBytes)
	if err != nil {
		if isNotExist(err) {
			return nil, nil
		}
		return nil, classifyStorageError(err)
	}
	binding, err := DecodeBinding(data, workspace)
	if err != nil {
		return nil, err
	}
	return &binding, nil
}

// Write 原子写入一份 forward binding。
//
// 目录链固定为 root → workspaces → <hash>，每级都要求真实目录（非符号链接）并收敛为 0700；
// 文件写入使用 storage 的原子替换 + 目录 fsync。调用方必须已经持有 attachments 锁。
func (r *Repository) Write(binding Binding) error {
	if err := ValidateBinding(binding); err != nil {
		return err
	}
	workspace := Canonical{Path: binding.WorkspacePath, Hash: binding.WorkspaceHash}
	directory, err := r.ensureWritableLayout(workspace.Hash)
	if err != nil {
		return err
	}
	document, err := EncodeBinding(binding)
	if err != nil {
		return err
	}
	path, err := r.paths.WorkspaceBindingFile(workspace.Hash)
	if err != nil {
		return bindingCorruptError("binding-path")
	}
	if err := storage.AtomicWritePrivateFile(path, document); err != nil {
		return protocolStateIOError(err)
	}
	_ = directory
	return nil
}

// Remove 删除 canonical workspace 的 forward binding。
//
// 文件不存在是幂等成功；目录保留（下一次 attach 复用同一 hash 目录）。符号链接或非普通文件
// 立即失败，绝不跟随链接删除别人的数据。
func (r *Repository) Remove(workspace Canonical) error {
	if err := workspace.Validate(); err != nil {
		return err
	}
	present, err := r.layoutReadable(workspace.Hash)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	path, err := r.paths.WorkspaceBindingFile(workspace.Hash)
	if err != nil {
		return bindingCorruptError("binding-path")
	}
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		return classifyStorageError(err)
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return bindingCorruptError("binding-not-regular")
	}
	if err := os.Remove(path); err != nil && !isNotExist(err) {
		return protocolStateIOError(err)
	}
	if err := storage.SyncDirectory(filepath.Dir(path)); err != nil {
		return protocolStateIOError(err)
	}
	return nil
}

// Observe 观察 workspace 路径是否仍然存在。
//
// 只有明确 ENOENT 才返回 PathMissing；权限/I-O/identity 变化都返回错误，调用方必须按
// “uncertain”处理（既不是 active 也不是可删除的 orphan）。
func (r *Repository) Observe(workspace Canonical) (PathStatus, error) {
	if err := workspace.Validate(); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(workspace.Path)
	if err != nil {
		if isNotExist(err) {
			return PathMissing, nil
		}
		return "", classifyStorageError(err)
	}
	observed, err := Canonicalize(resolved)
	if err != nil {
		return "", err
	}
	if observed.Path != workspace.Path || observed.Hash != workspace.Hash {
		return "", bindingCorruptError("workspace-identity-changed")
	}
	return PathPresent, nil
}

// ScanBySession 执行 kill 的 bounded flat scan。
//
// 它只在 reverse index 与 forward binding 不一致时使用：一次非递归 readdir、按 session ID 过滤、
// 结果按 workspaceHash 排序。条目数超过 maximum 立即返回 recovery limit；总 deadline 到期返回
// scan timeout。任何不安全条目都使整个 proof fail closed，不跳过它继续枚举。
func (r *Repository) ScanBySession(sessionID string, maximum int, deadline Expiry) ([]Binding, error) {
	if !session.ValidSessionID(sessionID) {
		return nil, bindingCorruptError("scan-session-id")
	}
	if maximum < 1 || maximum > MaxScanResults {
		return nil, protocolRecoveryLimit()
	}
	root := r.paths.WorkspacesRoot()
	info, err := storage.LstatIfPresent(root)
	if err != nil {
		return nil, classifyStorageError(err)
	}
	if info == nil {
		return []Binding{}, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, bindingCorruptError("workspaces-root-not-directory")
	}
	if _, err := storage.AssertDirectory(r.paths.Root(), "WORKSPACE_PARENT_NOT_DIRECTORY"); err != nil {
		return nil, classifyStorageError(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, classifyStorageError(err)
	}
	matches := make([]Binding, 0, 4)
	for _, entry := range entries {
		if deadline.Expired() {
			return nil, protocolScanTimeout()
		}
		if !hashDirectoryPattern.MatchString(entry.Name()) {
			return nil, bindingCorruptError("scan-entry-name")
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			return nil, bindingCorruptError("scan-entry-not-directory")
		}
		directoryPath, err := r.paths.WorkspaceDirectory(entry.Name())
		if err != nil {
			return nil, bindingCorruptError("scan-entry-path")
		}
		directoryInfo, err := storage.LstatIfPresent(directoryPath)
		if err != nil {
			return nil, classifyStorageError(err)
		}
		if directoryInfo == nil {
			// readdir 与 lstat 之间目录被删除：这是正常的并发删除，不是损坏。
			continue
		}
		if directoryInfo.Mode().Perm() != privateDirectoryMode {
			return nil, bindingCorruptError("scan-directory-mode")
		}
		bindingPath, err := r.paths.WorkspaceBindingFile(entry.Name())
		if err != nil {
			return nil, bindingCorruptError("scan-entry-path")
		}
		data, err := storage.ReadPrivateFileLimited(bindingPath, MaxBindingBytes)
		if err != nil {
			if isNotExist(err) {
				continue
			}
			return nil, classifyStorageError(err)
		}
		var parsed Binding
		if err := storage.DecodeVersionedJSON(data, &parsed, BindingSchemaVersion); err != nil {
			return nil, bindingCorruptError("scan-binding-schema")
		}
		if err := ValidateBinding(parsed); err != nil {
			return nil, err
		}
		if parsed.WorkspaceHash != entry.Name() {
			return nil, bindingCorruptError("scan-directory-hash-mismatch")
		}
		if parsed.SessionID != sessionID {
			continue
		}
		matches = append(matches, parsed)
		if len(matches) > maximum {
			return nil, protocolRecoveryLimit()
		}
	}
	sort.SliceStable(matches, func(left, right int) bool {
		return matches[left].WorkspaceHash < matches[right].WorkspaceHash
	})
	return matches, nil
}

// layoutReadable 校验 root/workspaces/<hash> 目录链是否可以安全读取。
//
// 返回 false 表示某级目录不存在（这一层没有绑定）；存在但不是真实目录、或权限不是 0700
// 都返回 corruption。
func (r *Repository) layoutReadable(hash string) (bool, error) {
	directory, err := r.paths.WorkspaceDirectory(hash)
	if err != nil {
		return false, bindingCorruptError("binding-directory")
	}
	for _, candidate := range []string{r.paths.Root(), r.paths.WorkspacesRoot(), directory} {
		info, err := storage.LstatIfPresent(candidate)
		if err != nil {
			return false, classifyStorageError(err)
		}
		if info == nil {
			return false, nil
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false, bindingCorruptError("workspace-directory-not-directory")
		}
		if info.Mode().Perm() != privateDirectoryMode {
			return false, bindingCorruptError("workspace-directory-mode")
		}
	}
	return true, nil
}

// ensureWritableLayout 创建并校验 binding 目录链。
func (r *Repository) ensureWritableLayout(hash string) (string, error) {
	if err := r.paths.EnsureRoot(); err != nil {
		return "", protocolStateIOError(err)
	}
	if err := storage.EnsurePrivateChildDirectory(r.paths.WorkspacesRoot()); err != nil {
		return "", protocolStateIOError(err)
	}
	directory, err := r.paths.WorkspaceDirectory(hash)
	if err != nil {
		return "", bindingCorruptError("binding-directory")
	}
	if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
		return "", protocolStateIOError(err)
	}
	return directory, nil
}
