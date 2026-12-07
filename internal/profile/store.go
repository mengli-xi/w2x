package profile

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"w2x/internal/config"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// Locks 是 profile 读改写的互斥与效果 fence；真实闸门/owner 协议由 storage/lock 负责。
// 用例测试可注入确定的互斥实现，不把生产 10 s 排队上限作为内容串行化测试的墙钟条件。
type Locks interface {
	// Acquire 返回覆盖整个读改写区间的互斥 handle，失败时不授权文件修改。
	Acquire(storage.LockResource, lock.Operation, string) (*lock.Handle, error)
	// AssertOwned 在发布前复核 handle 的所有权。
	AssertOwned(*lock.Handle) error
	// Release 在收尾后释放 handle，无法确认时由调用方返回 warning。
	Release(*lock.Handle) lock.ReleaseResult
}

// Store 固定一次命令的目录快照；锁只放在 HOME 的 go-v1 状态目录，不污染项目。
type Store struct {
	Dirs  discovery.Dirs
	Locks Locks
}

// New 构造隔离 HOME/cwd 的文件存储，不创建目录、不解析任何 Session。
func New(ctx context.Context, home, cwd string) (*Store, error) {
	dirs, err := discovery.Find(home, cwd)
	if err != nil {
		return nil, err
	}
	paths, err := storage.NewPaths(dirs.Home)
	if err != nil {
		return nil, profileError(discovery.Ref{}, dirs.Home, protocol.CodeProfileIO, "HOME_INVALID", err)
	}
	locks, err := lock.New(lock.Options{Paths: paths, WaitContext: ctx, WaitBudget: lock.DefaultWaitBudget})
	if err != nil {
		return nil, err
	}
	return &Store{dirs, locks}, nil
}

// Default 只读取 HOME/cwd；尤其不能读取 W2X_SESSION 或 attachment。
func Default(ctx context.Context) (*Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeProfileIO, "Profile home is unavailable", nil)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeProfileIO, "Profile working directory is unavailable", nil)
	}
	return New(ctx, home, cwd)
}

// Snapshot 是一次完整且已校验的文件快照，Content 的数组保留写入顺序。
type Snapshot struct {
	Ref     discovery.Ref
	Path    string
	Digest  string
	Content Content
}

func profileError(ref discovery.Ref, path, code, reason string, err error) *protocol.Error {
	message := "Profile file operation failed"
	switch code {
	case protocol.CodeProfileExists:
		message = "Profile already exists"
	case protocol.CodeProfileNotFound:
		message = "Profile does not exist"
	case protocol.CodeProfileCorrupt:
		message = "Profile file is invalid or unsafe"
	}
	e := protocol.Wrap(err, protocol.CategoryOperational, code, message, protocol.Object{"level": ref.Level, "name": ref.Name, "path": path, "reasonCode": reason})
	_, validRefErr := discovery.Parse(ref.String())
	if code == protocol.CodeProfileCorrupt && validRefErr == nil {
		e.WithHints(protocol.Hint{Code: "PROFILE_REMOVE_INVALID", Kind: protocol.HintRecovery,
			Message: "If only the content is invalid, remove it with --force; unsafe paths, writable-by-others files and files not owned by you are still refused",
			Command: protocol.HintCommandOrNil([]string{"profile", "remove"}, ref.String(), "--force")})
	}
	return e
}

// inspectPath 把目录安全、文件类型和配置权限一次转换成可信 lstat；内容错误不在此处判断。
func (s *Store) inspectPath(ref discovery.Ref, path string) (os.FileInfo, error) {
	for _, dir := range []string{filepath.Dir(filepath.Dir(path)), filepath.Dir(path)} {
		if _, err := storage.AssertDirectory(dir, "PROFILE_DIRECTORY_UNSAFE"); err != nil {
			return nil, profileError(ref, path, readCode(err), storage.ReasonOf(err), err)
		}
	}
	info, err := storage.AssertConfigFile(path)
	if err != nil {
		return nil, profileError(ref, path, readCode(err), storage.ReasonOf(err), err)
	}
	return info, nil
}

// readPath 不把缺失、损坏与 IO 混为一谈；所有失败带路径，绝不退回空 profile。
func (s *Store) readPath(ref discovery.Ref, path string) (Snapshot, error) {
	if _, err := s.inspectPath(ref, path); err != nil {
		return Snapshot{}, err
	}
	b, err := storage.ReadConfigFileLimited(path, config.ProfileFileBytes)
	if err != nil {
		return Snapshot{}, profileError(ref, path, readCode(err), storage.ReasonOf(err), err)
	}
	c, err := Decode(b, ref)
	if err != nil {
		return Snapshot{}, profileError(ref, path, protocol.CodeProfileCorrupt, "CONTENT_INVALID", err)
	}
	_, digest, err := canonical(c)
	if err != nil {
		return Snapshot{}, profileError(ref, path, protocol.CodeProfileCorrupt, "CONTENT_INVALID", err)
	}
	return Snapshot{ref, path, digest, c}, nil
}
func readCode(err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return protocol.CodeProfileNotFound
	}
	var unsafe *storage.UnsafeEntryError
	if errors.As(err, &unsafe) {
		return protocol.CodeProfileCorrupt
	}
	return protocol.CodeProfileIO
}

// Read 返回完整快照，不获取 mutation 锁；rename 让读者只看到旧文件或新文件。
func (s *Store) Read(ref discovery.Ref) (Snapshot, error) {
	path, err := s.Dirs.Path(ref, false)
	if err != nil {
		return Snapshot{}, err
	}
	return s.readPath(ref, path)
}

// List 分开逐文件判定与集合策略。当前合同：任何 *.json 损坏使整个列表失败；非 JSON 忽略。
// 顺序固定为 global、project，各级内按文件名升序；目录缺失视为空。
func (s *Store) List() ([]Snapshot, error) {
	result := []Snapshot{}
	for _, level := range []string{"global", "project"} {
		dir := s.Dirs.Global
		if level == "project" {
			dir = s.Dirs.Project
		}
		if dir == "" {
			continue
		}
		safe := true
		for _, p := range []string{filepath.Dir(dir), dir} {
			if _, err := storage.AssertDirectory(p, "PROFILE_DIRECTORY_UNSAFE"); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					safe = false
					break
				}
				return nil, profileError(discovery.Ref{Level: level}, dir, readCode(err), storage.ReasonOf(err), err)
			}
		}
		if !safe {
			continue
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, profileError(discovery.Ref{Level: level}, dir, protocol.CodeProfileIO, storage.ReasonOf(err), err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			ref, err := discovery.Parse(level + "/" + strings.TrimSuffix(entry.Name(), ".json"))
			if err != nil {
				return nil, profileError(discovery.Ref{Level: level, Name: strings.TrimSuffix(entry.Name(), ".json")}, path, protocol.CodeProfileCorrupt, "NAME_INVALID", err)
			}
			snapshot, err := s.readPath(ref, path)
			if err != nil {
				return nil, err
			}
			result = append(result, snapshot)
		}
	}
	return result, nil
}

// Result 表示文件 mutation 后的快照；正常 remove 返回删除前摘要，强制删除损坏内容则 Invalid=true、无摘要。
type Result struct {
	Snapshot
	Changed bool
	// Invalid 仅在显式删除损坏内容时为 true，摘要缺失不能伪造为空 profile 摘要。
	Invalid bool
}

// change 在按 canonical 文件路径派生的锁中执行读改写；锁持有期内不启动 goroutine，取消不遗弃 mutation。
func (s *Store) change(ref discovery.Ref, mode string, transform func(Content) (Content, error)) (result Result, warnings []protocol.Warning, err error) {
	path, err := s.Dirs.Path(ref, mode == "create" || mode == "save")
	if err != nil {
		return Result{}, nil, err
	}
	id, err := session.NewUUIDv4()
	if err != nil {
		return Result{}, nil, err
	}
	handle, err := s.Locks.Acquire(storage.ProfileLockResource(path), lock.OperationProfileMutate, id)
	if err != nil {
		if protocol.FromError(err).Code == protocol.CodeCancelled {
			return Result{}, nil, err
		}
		pe := protocol.FromError(err)
		if pe.Code == lock.CodeLocked {
			// 与 Rules/Record 一样暴露可重试的锁忙，不伪装成文件 IO 失败；文案与上下文属于 profile。
			details := protocol.Object{"level": ref.Level, "name": ref.Name, "path": path}
			for key, value := range pe.Details {
				details[key] = value
			}
			return Result{}, nil, protocol.NewError(pe.Category, pe.Code, "Profile file is locked by another mutation; retry the command", details)
		}
		e := profileError(ref, path, protocol.CodeProfileIO, pe.Code, err)
		for _, key := range []string{"reasonCode", "waitedMs"} {
			if value, ok := pe.Details[key]; ok {
				e.Details["lock"+key] = value
			}
		}
		return Result{}, nil, e
	}
	defer func() {
		released := s.Locks.Release(handle)
		if !released.Released && err == nil {
			warnings = append(warnings, protocol.Warning{Code: "PROFILE_LOCK_RELEASE_FAILED", Message: "Profile mutation completed but lock release was not confirmed", Details: protocol.Object{"level": ref.Level, "name": ref.Name, "path": path, "reasonCode": string(released.Reason)}})
		}
	}()
	// create 不需要解码已有普通文件：存在即 PROFILE_EXISTS，损坏也不能覆盖。
	if mode == "create" {
		if _, err := s.inspectPath(ref, path); err == nil {
			return Result{}, nil, profileError(ref, path, protocol.CodeProfileExists, "EEXIST", nil)
		} else if protocol.FromError(err).Code != protocol.CodeProfileNotFound {
			return Result{}, nil, err
		}
	}
	var removeInfo os.FileInfo
	removing := mode == "remove" || mode == "remove-force"
	if removing {
		info, err := s.inspectPath(ref, path)
		if err != nil {
			return Result{}, nil, err
		}
		if !ownedByCurrentUser(info) {
			return Result{}, nil, profileError(ref, path, protocol.CodeProfileCorrupt, "FILE_OWNER_MISMATCH", nil)
		}
		removeInfo = info
	}
	before, readErr := s.readPath(ref, path)
	invalid := false
	if mode == "remove-force" && readErr != nil {
		pe := protocol.FromError(readErr)
		if pe.Code == protocol.CodeProfileCorrupt && (pe.Details["reasonCode"] == "CONTENT_INVALID" || pe.Details["reasonCode"] == "FILE_TOO_LARGE") {
			// 只绕过内容解码，路径、类型、权限与 owner 已在 inspectPath / ownedByCurrentUser 证明。
			before = Snapshot{Ref: ref, Path: path}
			readErr = nil
			invalid = true
		}
	}
	missing := readErr != nil && protocol.FromError(readErr).Code == protocol.CodeProfileNotFound

	if readErr != nil && !(missing && (mode == "create" || mode == "save")) {
		return Result{}, nil, readErr
	}
	if missing {
		before = Snapshot{Ref: ref, Path: path, Content: Empty()}
	}
	if removing {
		// 删除前复核 inode 和 owner；锁只能约束 w2x writer，不能授权删除外部刚替换的文件。
		current, err := s.inspectPath(ref, path)
		if err != nil {
			return Result{}, nil, err
		}
		if !os.SameFile(removeInfo, current) || !ownedByCurrentUser(current) {
			return Result{}, nil, profileError(ref, path, protocol.CodeProfileCorrupt, "FILE_CHANGED", nil)
		}
		if err := s.Locks.AssertOwned(handle); err != nil {
			return Result{}, nil, err
		}
		if err := os.Remove(path); err != nil {
			return Result{}, nil, profileError(ref, path, protocol.CodeProfileIO, storage.ReasonOf(err), err)
		}
		if err := storage.SyncDirectory(filepath.Dir(path)); err != nil {
			return Result{}, nil, profileError(ref, path, protocol.CodeProfileIO, "DIRECTORY_SYNC_FAILED", err)
		}
		return Result{Snapshot: before, Changed: true, Invalid: invalid}, nil, nil
	}
	next, err := transform(before.Content)
	if err != nil {
		return Result{}, nil, err
	}
	next, err = Normalize(next, ref)
	if err != nil {
		return Result{}, nil, err
	}
	nextBytes, digest, err := canonical(next)
	if err != nil {
		return Result{}, nil, err
	}
	oldBytes, _, err := canonical(before.Content)
	if err != nil {
		return Result{}, nil, err
	}
	changed := missing || !bytes.Equal(oldBytes, nextBytes)
	if changed {
		// 只对真正发布的文件执行输出限额；原文件可用非转义 JSON 编码，no-op 不应重编码或误判损坏。
		data, _, err := Encode(next)
		if err != nil {
			return Result{}, nil, err
		}
		if err := s.Dirs.EnsureDirectory(path, ref.Level); err != nil {
			return Result{}, nil, err
		}
		if err := storage.AtomicWriteConfigFileGuarded(path, data, func() error { return s.Locks.AssertOwned(handle) }); err != nil {
			return Result{}, nil, profileError(ref, path, protocol.CodeProfileIO, storage.ReasonOf(err), err)
		}
	}
	return Result{Snapshot: Snapshot{ref, path, digest, next}, Changed: changed}, nil, nil
}

// Create 显式创建空 profile；已存在不能覆盖。
func (s *Store) Create(ref discovery.Ref) (Result, []protocol.Warning, error) {
	return s.change(ref, "create", func(Content) (Content, error) { return Empty(), nil })
}

// Remove 只删除当前用户拥有的安全普通文件，不删除目录；force 仅允许绕过内容损坏，不绕过路径/权限/所有权。
func (s *Store) Remove(ref discovery.Ref, force bool) (Result, []protocol.Warning, error) {
	mode := "remove"
	if force {
		mode = "remove-force"
	}
	return s.change(ref, mode, nil)
}

// Save 默认替换；merge 保留同名位置，并覆盖正文/优先级；不存在时创建。
func (s *Store) Save(ref discovery.Ref, content Content, merge bool) (Result, []protocol.Warning, error) {
	// 输入先验证，不允许无效导出先创建项目目录或进入目标锁。
	incoming, err := Normalize(content, ref)
	if err != nil {
		return Result{}, nil, err
	}
	return s.change(ref, "save", func(current Content) (Content, error) {
		if merge {
			return Merge(current, incoming), nil
		}
		return incoming, nil
	})
}
