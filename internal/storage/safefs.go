package storage

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

const (
	// PrivateDirectoryMode 是 w2x owned 目录的固定权限。
	PrivateDirectoryMode os.FileMode = 0o700
	// PrivateFileMode 是 w2x owned 状态文件的固定权限。
	PrivateFileMode os.FileMode = 0o600
	// maxOwnedDirectoryEntries 限制单层目录里 owned 清理允许看到的条目数。
	//
	// 锁目录/artifact 目录本来只有 owner.json 一项；设上限是为了让“只删自己拥有的目录”不会退化成对
	// 任意大目录的递归删除。
	maxOwnedDirectoryEntries = 64
	// maxOwnedDirectoryDepth 限制 owned 清理的递归深度。
	maxOwnedDirectoryDepth = 4
)

// UnsafeEntryError 表示文件系统条目不满足 w2x owned layout 的安全前置条件。
//
// 上层（state repository 或 lock）把它折算成稳定的 SESSION_STATE_IO_FAILED reasonCode；
// 这里不暴露具体路径，避免错误输出泄漏用户目录。
type UnsafeEntryError struct {
	// Reason 是稳定的机器可读原因，例如 FILE_NOT_REGULAR、FILE_MODE_INVALID、FILE_TOO_LARGE。
	Reason string
}

func (e *UnsafeEntryError) Error() string {
	return "storage: unsafe filesystem entry (" + e.Reason + ")"
}

// unsafeEntry 构造一个带稳定 reason 的安全错误。
func unsafeEntry(reason string) error { return &UnsafeEntryError{Reason: reason} }

// EnsurePrivateDirectoryChain 从 base 起逐级创建并校验 owned 目录，每级权限固定为 0700。
//
// base 由调用方提供（例如 HOME），允许本身是符号链接；components 里的每一级都是 w2x owned 路径，
// 必须是真实目录：已存在的分量若是符号链接或类型不对立即失败，绝不跟随链接写入。
func EnsurePrivateDirectoryChain(base string, components ...string) error {
	info, err := os.Stat(base)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return unsafeEntry("BASE_NOT_DIRECTORY")
	}
	current := base
	for _, component := range components {
		child, err := directChild(current, component)
		if err != nil {
			return err
		}
		if err := createPrivateDirectoryIfMissing(child, "PATH_NOT_DIRECTORY"); err != nil {
			return err
		}
		current = child
	}
	return nil
}

// EnsurePrivateChildDirectory 创建或校验一个 owned 子目录，并把权限收敛为 0700。
//
// 目录的父级必须是真实目录（不是符号链接）；动态段由 Paths 先行校验，所以这里只要求路径已经是
// clean 的绝对路径。已存在的目录若是符号链接或非目录立即失败，绝不沿链接写入。
func EnsurePrivateChildDirectory(directory string) error {
	if err := assertCleanPath(directory); err != nil {
		return err
	}
	if _, err := assertDirectory(parentOf(directory), "PARENT_NOT_DIRECTORY"); err != nil {
		return err
	}
	return createPrivateDirectoryIfMissing(directory, "CHILD_NOT_DIRECTORY")
}

// CreatePrivateDirectoryExclusive 原子创建并校验一个 owned 子目录。
//
// 已存在时把 EEXIST 原样交给调用方（锁层据此判断 owner/stale），不做任何回收；这样 mkdir 的
// create-if-absent 语义才是“谁成功谁持有锁”的唯一裁决点。
func CreatePrivateDirectoryExclusive(directory string) error {
	if err := assertCleanPath(directory); err != nil {
		return err
	}
	if _, err := assertDirectory(parentOf(directory), "PARENT_NOT_DIRECTORY"); err != nil {
		return err
	}
	if err := os.Mkdir(directory, PrivateDirectoryMode); err != nil {
		return err
	}
	if _, err := assertDirectory(directory, "CHILD_NOT_DIRECTORY"); err != nil {
		return err
	}
	return os.Chmod(directory, PrivateDirectoryMode)
}

// AssertDirectory 校验路径是非符号链接目录并返回其 lstat 结果。
func AssertDirectory(target, reason string) (os.FileInfo, error) {
	return assertDirectory(target, reason)
}

// LstatIfPresent 读取 lstat；不存在返回 (nil, nil)，其他错误原样返回。
func LstatIfPresent(target string) (os.FileInfo, error) {
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return info, nil
}

// AtomicWritePrivateFile 原子写入一个 0600 私有文件。
//
// rename 之前失败时已有目标保持原样；rename 成功后再失败返回 *DurabilityError，表示目标已被替换但
// 目录项尚未确认持久化——调用方不能把它当成“写入没有发生”。
func AtomicWritePrivateFile(target string, data []byte) error {
	return atomicWritePrivateFile(target, bytes.NewReader(data), SyncDirectory, nil)
}

// AtomicWritePrivateFileGuarded 在 rename 之前执行一次 fence，语义与 AtomicWritePrivateFile 相同。
//
// 它用于“把 pointer 发布交给唯一 writer”的场景（例如 Rule HEAD/current pointer）：owner-token
// 复核必须发生在 temp 已 fsync、目标尚未替换的那一刻。只把 fence 放在调用方函数的入口，会让锁在
// 这段写入窗口内被回收后仍然落盘；rename 之后再做 fence 又已经无法撤销写入。fence 返回错误时目标
// 保持原样，临时文件被清理。
func AtomicWritePrivateFileGuarded(target string, data []byte, fence func() error) error {
	if fence == nil {
		return AtomicWritePrivateFile(target, data)
	}
	return atomicWritePrivateFile(target, bytes.NewReader(data), SyncDirectory, fence)
}

// DurabilityError 表示目标文件已经完成 rename 发布或替换，但随后的目录 fsync 失败。
//
// rename 是不可回滚的：此时新内容已在文件系统缓存中可见，只是断电后可能回退到旧内容。必须把这种
// “已替换但未确认持久化”与普通写入失败区分开，否则调用方会误以为磁盘上仍是旧状态而重复执行已经
// 落盘的 mutation，或反过来把已替换的文件当成没写过。
type DurabilityError struct {
	// Reason 是稳定的机器可读原因；当前只有 DIRECTORY_SYNC_FAILED。
	Reason string
	// err 是底层 fsync 错误，只用于 errors.Is/As 与诊断，不进入 stdout。
	err error
}

func (e *DurabilityError) Error() string {
	return "storage: durability of the published target is unconfirmed (" + e.Reason + ")"
}

// Unwrap 返回底层错误，供调用方判断 ENOSPC 等具体原因。
func (e *DurabilityError) Unwrap() error { return e.err }

// CreatePrivateFileExclusive 以 create-if-absent 语义发布一个 0600 私有文件。
//
// 目标已存在时返回满足 errors.Is(err, fs.ErrExist) 的错误，绝不覆盖已有文件——这是锁 owner 发布
// 的 no-replace 保证（锁用 CreateLockOwnerExclusive 复用本协议并显式选同步）：目录可能在 mkdir
// 与写入之间被别人回收重建，覆盖写会把别人的 owner 替换成自己的。
// 文件先完整写入并 fsync，再 fsync 父目录；任一步失败都只清理本次创建的那个 inode（用 dev/ino 复核）。
func CreatePrivateFileExclusive(target string, data []byte) error {
	return createPrivateFileExclusive(target, data, (*os.File).Sync, SyncDirectory)
}

// createPrivateFileExclusive 共用 owner 独占发布的安全检查；同步策略由窄入口选定。
func createPrivateFileExclusive(target string, data []byte, syncFile func(*os.File) error, syncDir func(string) error) error {
	directory := filepath.Dir(target)
	if _, err := assertDirectory(directory, "WRITE_PARENT_NOT_DIRECTORY"); err != nil {
		return err
	}
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY|openNoFollow, PrivateFileMode)
	if err != nil {
		return err
	}
	info, statErr := file.Stat()
	cleanup := func() {
		// 只在路径仍指向本次创建的 inode 时删除，避免误删刚被别人替换掉的文件。
		if statErr != nil {
			return
		}
		if current, currentErr := os.Lstat(target); currentErr == nil && os.SameFile(current, info) {
			_ = os.Remove(target)
		}
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		cleanup()
		return err
	}
	// chmod 走已打开的 fd，不按路径二次查找：目录若在这中间被别人回收重建，路径 chmod 会改到对方文件上。
	// umask 可能把 OpenFile 的 0600 收紧，而 reader 要求恰好 0600。
	if err := file.Chmod(PrivateFileMode); err != nil {
		_ = file.Close()
		cleanup()
		return err
	}
	if err := syncFile(file); err != nil {
		_ = file.Close()
		cleanup()
		return err
	}
	if err := file.Close(); err != nil {
		cleanup()
		return err
	}
	if err := syncDir(directory); err != nil {
		cleanup()
		return err
	}
	return nil
}

// OpenPrivateAppendFile 打开（必要时创建）一个 0600 追加写文件，并拒绝符号链接。
//
// 追加日志（例如 Session 诊断）需要的是“单次追加一行、并发写者不交错半行”，因此这里固定
// O_APPEND：每次 Write 都落到文件当前末尾，内核保证单次 write 不被拆开。调用方仍必须自己：
//   - 打开前 lstat，拒绝符号链接/非普通文件并核对字节上限；
//   - 打开后用 os.SameFile 比较 lstat 与本次 fd：O_NOFOLLOW 只挡“打开瞬间已经是符号链接”，
//     不挡“统计与打开之间被换成另一个普通文件”。
//
// 这里只负责安全打开与 0600 收敛，不做轮转、不决定上限、不吞错误：这些属于调用方的日志策略。
func OpenPrivateAppendFile(target string) (*os.File, error) {
	if err := assertCleanPath(target); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_APPEND|openNoFollow, PrivateFileMode)
	if err != nil {
		return nil, err
	}
	// chmod 走已打开的 fd：umask 可能把 OpenFile 的 0600 收紧，而 reader 要求恰好 0600。
	if err := file.Chmod(PrivateFileMode); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// ReadPrivateFileLimited 有上限地读取一个 0600 私有文件。
//
// 不存在返回满足 errors.Is(err, fs.ErrNotExist) 的错误；符号链接、非普通文件、宽权限和超限都失败，
// 调用方永远不会拿到半截内容或跟随链接得到的他人文件。上限之外多读一个字节用于区分“恰好达到上限”
// 和 oversize。
func ReadPrivateFileLimited(target string, maximumBytes int) ([]byte, error) {
	return readFileLimited(target, maximumBytes, checkPrivateRegularFile)
}

// ReadConfigFileLimited 有界读取用户配置：拒绝链接/非普通文件和 group/other 可写，允许 checkout 的 0644。
// 不把只读开放权限误判为不安全；打开后重新校验实际 handle，防止路径检查后换入不安全文件。
func ReadConfigFileLimited(target string, maximumBytes int) ([]byte, error) {
	return readFileLimited(target, maximumBytes, checkConfigRegularFile)
}

// AssertConfigFile 返回安全配置文件的 lstat，用于创建与删除边界；不跟随最后一个分量的链接。
func AssertConfigFile(target string) (os.FileInfo, error) {
	info, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	if err := checkConfigRegularFile(info); err != nil {
		return nil, err
	}
	return info, nil
}

func readFileLimited(target string, maximumBytes int, check func(os.FileInfo) error) ([]byte, error) {
	if maximumBytes < 0 {
		return nil, unsafeEntry("READ_LIMIT_INVALID")
	}
	info, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	if err := check(info); err != nil {
		return nil, err
	}
	if info.Size() > int64(maximumBytes) {
		return nil, unsafeEntry("FILE_TOO_LARGE")
	}
	file, err := os.OpenFile(target, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	// lstat 只是路径预检；原子 rename 可以在这之间换掉 inode，安全条件必须在真正打开的 handle 上重验。
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if err := check(opened); err != nil {
		return nil, err
	}
	if opened.Size() > int64(maximumBytes) {
		return nil, unsafeEntry("FILE_TOO_LARGE")
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(maximumBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maximumBytes {
		return nil, unsafeEntry("FILE_TOO_LARGE")
	}
	return data, nil
}

// RemoveOwnedDirectory 删除一个已校验过的 owned 目录。
//
// 它不做 `rm -rf` 式的宽泛递归：每层先限制条目数，遇到符号链接或非目录非普通文件的条目立即失败，
// 只有调用方已经通过 owner/stale 校验的锁目录或 artifact 目录才允许使用。
func RemoveOwnedDirectory(target string) error {
	if err := RemoveOwnedDirectoryDeferredSync(target); err != nil {
		return err
	}
	return SyncDirectory(filepath.Dir(target))
}

// RemoveOwnedDirectoryDeferredSync 按同样的 owned 类型与容量限制删除目录，但由调用方稍后同步父目录。
//
// 仅用于同批删除共享目录屏障的场景；调用方必须在发布完成 checkpoint 前同步父目录，并能在
// 中断后重做清理与屏障。普通删除应使用 RemoveOwnedDirectory，不能仅凭 ENOENT 宣告持久化完成。
func RemoveOwnedDirectoryDeferredSync(target string) error {
	return removeOwnedDirectory(target, 0)
}

// RenameNoReplace 用内核原子 no-replace rename 移动目录或文件。
//
// 目标存在时保留 RENAME_TARGET_EXISTS，并支持 errors.Is(err, fs.ErrExist)。平台或文件系统
// 不支持时显式失败，绝不退回 lstat + 普通 rename；source 不存在仍支持 fs.ErrNotExist。
func RenameNoReplace(source, target string) error {
	err := renameNoReplace(source, target)
	if errors.Is(err, fs.ErrExist) {
		return errors.Join(unsafeEntry("RENAME_TARGET_EXISTS"), err)
	}
	return err
}

// SyncDirectory 把目录项变更刷到磁盘。
func SyncDirectory(directory string) error {
	file, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return file.Sync()
}

// ReasonOf 把底层错误折算成稳定的 reasonCode，供错误 details 使用。
//
// 它只做分类，不把原始错误文本（可能包含路径）带进输出。
func ReasonOf(err error) string {
	var unsafeErr *UnsafeEntryError
	if errors.As(err, &unsafeErr) {
		return unsafeErr.Reason
	}
	// DurabilityError 有自己的稳定原因：它表示目标已被替换，与普通 IO/ENOENT 分类必须可区分。
	var durabilityErr *DurabilityError
	if errors.As(err, &durabilityErr) {
		return durabilityErr.Reason
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "ENOENT"
	case errors.Is(err, fs.ErrPermission):
		return "EACCES"
	case errors.Is(err, fs.ErrExist):
		return "EEXIST"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		for name, candidate := range errnoNames {
			if errno == candidate {
				return name
			}
		}
		return fmt.Sprintf("ERRNO_%d", int(errno))
	}
	return "IO_FAILED"
}

// assertCleanPath 拒绝未 clean 的路径，避免调用方用 `..` 或多余分隔符绕过父级校验。
func assertCleanPath(target string) error {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target || filepath.Base(target) == ".." {
		return unsafeEntry("PATH_NOT_CLEAN")
	}
	return nil
}

// parentOf 返回父目录；路径已通过 assertCleanPath，因此可以直接取 Dir。
func parentOf(target string) string { return filepath.Dir(target) }

// assertDirectory 校验非符号链接目录；reason 用于区分调用点。
func assertDirectory(target, reason string) (os.FileInfo, error) {
	info, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, unsafeEntry(reason)
	}
	return info, nil
}

// createPrivateDirectoryIfMissing 创建缺失目录，并把已存在目录校验成 0700。
func createPrivateDirectoryIfMissing(target, reason string) error {
	if err := os.Mkdir(target, PrivateDirectoryMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, err := assertDirectory(target, reason); err != nil {
		return err
	}
	return os.Chmod(target, PrivateDirectoryMode)
}

// assertReplaceableTarget 要求已存在的目标必须是 0600 普通文件。
func assertReplaceableTarget(target string) error {
	info, err := LstatIfPresent(target)
	if err != nil || info == nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return unsafeEntry("WRITE_TARGET_NOT_REGULAR")
	}
	if info.Mode().Perm() != PrivateFileMode {
		return unsafeEntry("FILE_MODE_INVALID")
	}
	return nil
}

// checkPrivateRegularFile 校验非符号链接、普通文件和恰好 0600 权限。
func checkPrivateRegularFile(info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return unsafeEntry("FILE_NOT_REGULAR")
	}
	if info.Mode().Perm() != PrivateFileMode {
		return unsafeEntry("FILE_MODE_INVALID")
	}
	return nil
}

// atomicWritePrivateFile 是 AtomicWritePrivateFile 的 reader 版本，便于测试模拟写入中途失败。
//
// syncDir 注入目录 fsync，使测试能覆盖“rename 成功但目录 fsync 失败”这一不可回滚的窗口。
func atomicWritePrivateFile(target string, content io.Reader, syncDir func(string) error, fence func() error) error {
	return atomicWriteFile(target, content, syncDir, fence, assertReplaceableTarget, os.Rename)
}

// AtomicWriteConfigFileGuarded 接受安全的只读开放目标，仍使用 0600 temp + fsync + fence + rename。
// 不能先 chmod 旧文件再调用私有 writer：后续失败会留下未经内容 commit 的权限副作用。
func AtomicWriteConfigFileGuarded(target string, data []byte, fence func() error) error {
	return atomicWriteFile(target, bytes.NewReader(data), SyncDirectory, fence, func(path string) error {
		_, err := AssertConfigFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}, os.Rename)
}

// AtomicRewriteConfigFileGuarded 只重写已存在的安全配置文件，保留其普通权限位，不保留 setuid/setgid 等特殊位。
// 临时文件仍以 0600 创建，完整写入后在 fd 上应用原 Perm() 再同步、发布；其他 writer 的 0600 契约不变。
// 发布前复核权限，若已观察到被收紧或改变就拒绝，不能用旧权限覆盖新权限；fence 的失败语义与私有 writer 一致。
func AtomicRewriteConfigFileGuarded(target string, data []byte, fence func() error) error {
	info, err := AssertConfigFile(target)
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	checkTarget := func(path string) error {
		current, err := AssertConfigFile(path)
		if err != nil {
			return err
		}
		if current.Mode().Perm() != mode {
			return unsafeEntry("FILE_MODE_CHANGED")
		}
		return nil
	}
	guard := func() error {
		if fence != nil {
			if err := fence(); err != nil {
				return err
			}
		}
		return checkTarget(target)
	}
	return atomicWriteFileSynced(target, bytes.NewReader(data), mode, (*os.File).Sync, SyncDirectory, guard, checkTarget, os.Rename)
}

func checkConfigRegularFile(info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return unsafeEntry("FILE_NOT_REGULAR")
	}
	if info.Mode().Perm()&0o022 != 0 {
		return unsafeEntry("FILE_MODE_INVALID")
	}
	return nil
}

func atomicWriteFile(target string, content io.Reader, syncDir func(string) error, fence func() error, checkTarget func(string) error, rename func(string, string) error) error {
	return atomicWriteFileSynced(target, content, PrivateFileMode, (*os.File).Sync, syncDir, fence, checkTarget, rename)
}

// atomicWriteFileSynced 复用完整 writer 协议；普通持久文件始终由上面的入口选择 File.Sync。
func atomicWriteFileSynced(target string, content io.Reader, mode os.FileMode, syncFile func(*os.File) error, syncDir func(string) error, fence func() error, checkTarget func(string) error, rename func(string, string) error) error {
	directory := filepath.Dir(target)
	if _, err := assertDirectory(directory, "WRITE_PARENT_NOT_DIRECTORY"); err != nil {
		return err
	}
	if err := checkTarget(target); err != nil {
		return err
	}
	token, err := randomToken()
	if err != nil {
		return err
	}
	temporary, err := directChild(directory, "."+filepath.Base(target)+"."+token+".tmp")
	if err != nil {
		return err
	}

	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, PrivateFileMode)
	if err != nil {
		return err
	}
	// O_EXCL 成功才说明临时文件属于本次调用；失败时绝不删除同名的他人文件。
	createdInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			if current, err := os.Lstat(temporary); err == nil && os.SameFile(current, createdInfo) {
				_ = os.Remove(temporary)
			}
		}
	}()

	handle := file
	defer func() { _ = handle.Close() }()
	if _, err := io.Copy(handle, content); err != nil {
		return err
	}
	// chmod 必须落在 rename 之前的 fd 上：rename 之后按路径 chmod 会改到可能已被别人替换的目录项，
	// 而且会让“rename 之后只剩目录 fsync 一步”的失败语义不再清晰。
	// umask 可能收紧创建权限；完整写入后应用入口选定的权限。私有入口固定 0600，配置重写只用原 Perm()。
	if err := handle.Chmod(mode); err != nil {
		return err
	}
	if err := syncFile(handle); err != nil {
		return err
	}
	if err := handle.Close(); err != nil {
		return err
	}
	// fence 是发布 pointer 前的最后一次所有权复核：锁必须在 rename 之前仍属于本次调用，
	// 否则放弃本次写入（临时文件由 defer 清理），不产生任何可见替换。
	if fence != nil {
		if err := fence(); err != nil {
			return err
		}
	}
	if err := rename(temporary, target); err != nil {
		return err
	}
	renamed = true
	if err := syncDir(directory); err != nil {
		// rename 已经生效，无法回滚；用 DurabilityError 如实告诉调用方“已替换但未持久化”。
		return &DurabilityError{Reason: "DIRECTORY_SYNC_FAILED", err: err}
	}
	return nil
}

// removeOwnedDirectory 递归删除 owned 目录内容，并对每层做类型与条目上限校验。
func removeOwnedDirectory(target string, depth int) error {
	if depth > maxOwnedDirectoryDepth {
		return unsafeEntry("OWNED_DIRECTORY_TOO_DEEP")
	}
	if _, err := assertDirectory(target, "REMOVE_TARGET_NOT_DIRECTORY"); err != nil {
		return err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	if len(entries) > maxOwnedDirectoryEntries {
		return unsafeEntry("OWNED_DIRECTORY_TOO_LARGE")
	}
	for _, entry := range entries {
		child := filepath.Join(target, entry.Name())
		info, err := os.Lstat(child)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			return unsafeEntry("OWNED_DIRECTORY_SYMLINK")
		case info.IsDir():
			// 递归调用自己会删除该子目录本身，这里不能再删一次。
			if err := removeOwnedDirectory(child, depth+1); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := os.Remove(child); err != nil {
				return err
			}
		default:
			return unsafeEntry("OWNED_DIRECTORY_CONTENT_INVALID")
		}
	}
	return os.Remove(target)
}

// randomToken 生成 16 字节随机十六进制 token，供临时文件与 quarantine 名使用。
func randomToken() (string, error) {
	var buffer [16]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer[:]), nil
}
