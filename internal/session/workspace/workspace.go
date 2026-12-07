// Package workspace 实现 workspace attachment 的持久化侧：canonical workspace identity、
// forward binding 文件、attachment epoch/journal 文件，以及只读的 nearest binding discovery。
//
// 职责边界：
//   - 只做“workspace 路径 ↔ hashed 目录 ↔ binding 记录”的严格读写与 schema 校验；
//   - 提供 nearest ancestor discovery，并让只读调用方能在 epoch/journal 稳定时接受快照；
//   - 不实现 attachment 事务（epoch 推进、journal 发布与 replay 属于 internal/session/attach），
//     不获取 mutation 锁、不读环境变量、不读系统时间、不启动进程。
//
// 所有路径都来自 internal/storage 的 go-v1 布局。
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// 稳定错误码。
//
// 它们同时出现在只读 discovery 与 attach/detach 命令里；同一个事实必须给出同一个机器可读码。
const (
	// CodeUnavailable 表示当前工作目录已删除/不可访问，或 realpath 失败。
	CodeUnavailable = "SESSION_WORKSPACE_UNAVAILABLE"
	// CodePathTooLong 表示 canonical workspace path 超过 4096 UTF-8 bytes。
	CodePathTooLong = "SESSION_WORKSPACE_PATH_TOO_LONG"
	// CodeBindingCorrupt 表示 binding 文件与其目录/路径/hash 不一致，或 schema 不安全。
	CodeBindingCorrupt = session.CodeWorkspaceBindingCorrupt
	// CodeScanTimeout 表示 kill 的 bounded flat scan 在预算内没有完成。
	CodeScanTimeout = "SESSION_WORKSPACE_SCAN_TIMEOUT"
	// CodeRecoveryLimit 表示 attachment 损坏恢复超过 32 条硬上限。
	CodeRecoveryLimit = "SESSION_ATTACHMENT_RECOVERY_LIMIT"
	// CodeRecoveryRequired 表示只读路径遇到 pending journal 或稳定窗口内无法证明快照一致。
	CodeRecoveryRequired = "SESSION_ATTACHMENT_RECOVERY_REQUIRED"
	// CodeRecoveryFailed 表示 epoch/journal 组合违反写序，无法在不改写的前提下解释。
	CodeRecoveryFailed = "SESSION_ATTACHMENT_RECOVERY_FAILED"
)

const (
	// MaxPathBytes 是 canonical workspace path 的字节上限（契约固定 4096）。
	MaxPathBytes = 4096
	// MaxBindingBytes 是单个 binding canonical JSON 的字节上限（契约固定 8 KiB）。
	MaxBindingBytes = 8 * 1024
	// MaxEpochBytes 是 epoch seqlock 文件的字节上限。
	MaxEpochBytes = 8 * 1024
	// MaxJournalBytes 是 attachment journal 的序列化字节上限（契约固定 1 MiB）。
	MaxJournalBytes = 1024 * 1024
	// MaxScanResults 是 kill fallback flat scan 允许返回的 binding 数量上限（与恢复硬上限一致）。
	MaxScanResults = 32
	// MaxAncestorDepth 是实时向上枚举父目录的深度上限。
	//
	// 深度上限只是防御异常 cwd（例如病态长度的相对路径）；正常路径远小于该值。
	MaxAncestorDepth = 256
)

// Canonical 是 realpath 之后的 workspace identity。
//
// Hash 永远由 Path 的 UTF-8 字节重新计算；任何“record hash 与 path 不一致”都属于损坏，
// 不能被当成“有 hash 就信 hash”继续使用。
type Canonical struct {
	// Path 是 OS cwd 的 realpath 结果（保留大小写与 Unicode，不折叠）。
	Path string
	// Hash 是 Path 的 SHA-256 小写 hex。
	Hash string
}

// Hash 计算 canonical workspace hash。
//
// 语义固定为 lowercase hex SHA-256(UTF-8 bytes of realpath(workspace))；调用方必须先给出
// canonical path，本函数不自行 realpath。
func Hash(path string) (string, error) {
	if err := validatePathSyntax(path); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:]), nil
}

// Canonicalize 把 realpath 观察结果规范成 Canonical。
//
// 只做契约允许的规范化：去尾部 path separator（根目录除外）、保留大小写/Unicode、不做
// lowercase 或 Unicode normalization。空、非绝对、含 NUL 或超长路径都失败，避免持久化一个
// 无法稳定比较或无法写入的记录。
func Canonicalize(path string) (Canonical, error) {
	if path == "" || strings.ContainsRune(path, 0) || !filepath.IsAbs(path) {
		return Canonical{}, protocol.NewError(protocol.CategoryOperational, CodeUnavailable,
			"Workspace path could not be resolved", nil)
	}
	root := filepath.VolumeName(path) + string(filepath.Separator)
	normalized := path
	for len(normalized) > len(root) && strings.HasSuffix(normalized, string(filepath.Separator)) {
		normalized = normalized[:len(normalized)-1]
	}
	if err := validatePathSyntax(normalized); err != nil {
		return Canonical{}, err
	}
	hash, err := Hash(normalized)
	if err != nil {
		return Canonical{}, err
	}
	return Canonical{Path: normalized, Hash: hash}, nil
}

// Validate 校验一个已给出的 Canonical 内部自洽。
func (c Canonical) Validate() error {
	if err := validatePathSyntax(c.Path); err != nil {
		return err
	}
	hash, err := Hash(c.Path)
	if err != nil {
		return err
	}
	if hash != c.Hash {
		return bindingCorruptError("workspace-hash-mismatch")
	}
	return nil
}

// validatePathSyntax 校验可持久化的 workspace path。
func validatePathSyntax(path string) error {
	if path == "" || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return protocol.NewError(protocol.CategoryOperational, CodeUnavailable,
			"Workspace path could not be resolved", nil)
	}
	if len([]byte(path)) > MaxPathBytes {
		return protocol.NewError(protocol.CategoryOperational, CodePathTooLong,
			"Workspace path exceeds the 4096-byte limit", nil)
	}
	return nil
}

// Ancestors 返回从 workspace 自身到 filesystem root 的 canonical 列表。
//
// 顺序本身就是 nearest-parent precedence：先看当前目录，再逐级向上。每个祖先都重新计算 hash，
// 因此调用方可以按 hash 做直接路径查找，不需要扫描 workspace root。
func Ancestors(workspace Canonical) ([]Canonical, error) {
	if err := workspace.Validate(); err != nil {
		return nil, err
	}
	result := make([]Canonical, 0, 8)
	cursor := workspace.Path
	for depth := 0; depth <= MaxAncestorDepth; depth++ {
		hash, err := Hash(cursor)
		if err != nil {
			return nil, err
		}
		result = append(result, Canonical{Path: cursor, Hash: hash})
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return result, nil
		}
		cursor = parent
	}
	return nil, protocol.NewError(protocol.CategoryOperational, CodeUnavailable,
		"Workspace ancestor chain is too deep", nil)
}

// Identity 是“当前 workspace 是谁”的注入端口。
//
// 真实实现只能使用 OS cwd + realpath：`PWD` 可能过期或由调用者伪造，不能作为 identity。
type Identity interface {
	// Current 返回当前进程工作目录的 canonical workspace。
	Current() (Canonical, error)
}

// OSIdentity 是生产 Identity：os.Getwd + filepath.EvalSymlinks。
type OSIdentity struct {
	// Cwd 默认 os.Getwd。
	Cwd func() (string, error)
	// RealPath 默认 filepath.EvalSymlinks。
	RealPath func(string) (string, error)
}

// Current 解析当前 workspace。
func (i OSIdentity) Current() (Canonical, error) {
	cwdFn := i.Cwd
	if cwdFn == nil {
		cwdFn = os.Getwd
	}
	realPathFn := i.RealPath
	if realPathFn == nil {
		realPathFn = filepath.EvalSymlinks
	}
	cwd, err := cwdFn()
	if err != nil {
		return Canonical{}, protocol.NewError(protocol.CategoryOperational, CodeUnavailable,
			"Current working directory is unavailable", nil)
	}
	resolved, err := realPathFn(cwd)
	if err != nil {
		return Canonical{}, protocol.NewError(protocol.CategoryOperational, CodeUnavailable,
			"Current working directory could not be resolved", nil)
	}
	return Canonicalize(resolved)
}

// bindingCorruptError 构造“binding 与其目录/路径/hash 不一致”的稳定错误。
func bindingCorruptError(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeBindingCorrupt,
		"Workspace attachment record is inconsistent", protocol.Object{"reason": reason})
}

// classifyStorageError 把 storage 原语错误折算成稳定 workspace 错误。
//
// “不存在”必须原样交给调用方（ENOENT 决定 orphan 与 absent），其余不安全/IO 失败统一按
// 无法证明的 binding 状态 fail closed，不把它们当成“没有绑定”。
func classifyStorageError(err error) error {
	if err == nil {
		return nil
	}
	if storage.ReasonOf(err) == "ENOENT" {
		return err
	}
	return protocol.Wrap(err, protocol.CategoryOperational, CodeBindingCorrupt,
		"Workspace attachment record could not be read safely",
		protocol.Object{"reasonCode": storage.ReasonOf(err)})
}

// Expiry 是 bounded scan 的单调预算判断。
//
// 它由调用方用注入的时钟构造，因此测试不需要真实等待；nil 表示不限制（只用于明确有别的
// 上界保护的调用点）。
type Expiry func() bool

// Expired 判断预算是否已用尽。
func (e Expiry) Expired() bool { return e != nil && e() }

// protocolStateIOError 把文件系统失败折算成稳定的 SESSION_STATE_IO_FAILED。
func protocolStateIOError(err error) *protocol.Error {
	return protocol.Wrap(err, protocol.CategoryOperational, session.CodeStateIOFailed,
		"Workspace attachment could not be written safely",
		protocol.Object{"reasonCode": storage.ReasonOf(err)})
}

// protocolRecoveryLimit 构造 attachment 恢复硬上限错误。
func protocolRecoveryLimit() *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecoveryLimit,
		"Workspace attachment recovery exceeds the 32-binding limit", nil)
}

// protocolScanTimeout 构造 flat scan 超时错误。
func protocolScanTimeout() *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeScanTimeout,
		"Workspace binding scan did not finish within its deadline", nil)
}

// RecoveryRequiredError 构造“只读快照不稳定，需要先收敛事务”的错误。
func RecoveryRequiredError(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecoveryRequired,
		"A pending workspace attachment transaction must be reconciled first",
		protocol.Object{"reason": reason})
}

// isNotExist 判断错误是否表示“明确不存在”。
func isNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }
