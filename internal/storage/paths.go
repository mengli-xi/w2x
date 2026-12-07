// Package storage 定义 w2x 的本地状态布局，以及安全文件读写和严格 JSON 解码原语。
//
// 状态根固定为 <HOME>/.w2x/go-v1；HOME 由调用方注入，本包不读环境变量，也不提供
// 根目录覆盖开关。包内只做路径解析与文件系统原语，不定义 session.json 等业务 schema、不启动进程、
// 不创建目录之外的其他副作用。需要建目录时调用方必须显式调用 Ensure* / Create* 函数。
package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
)

const (
	// baseDirName 是 w2x 工具目录名；Session 状态只允许位于其下的 go-v1 namespace。
	baseDirName = ".w2x"
	// namespaceDirName 是固定的状态命名空间；已有状态与索引依赖此布局。
	namespaceDirName = "go-v1"

	sessionsDirName   = "sessions"
	namesDirName      = "names"
	workspacesDirName = "workspaces"
	locksDirName      = "locks"
	operationsDirName = "operations"
	receiptsDirName   = "receipts"
	runtimeDirName    = "runtime"
	// transactionsDirName 存放 attachment 事务的 epoch seqlock 与 write-ahead journal。
	//
	// 它与 workspaces/ 分开：binding 是稳定事实，epoch/journal 是短暂事务证据，两者的读取/丢弃语义不同。
	transactionsDirName = "transactions"
	// workspaceBindingFileName 是每个 hashed workspace 目录下唯一的 forward binding 文件。
	workspaceBindingFileName = "attachment.json"
	// attachmentEpochFileName 是 attachment seqlock 文件。
	attachmentEpochFileName = "attachment-epoch.json"
	// attachmentJournalFileName 是 attachment write-ahead journal 文件。
	attachmentJournalFileName = "attachment.json"

	// personalDirName 是 personal 产物独占的本地数据根（feedback、正则统计、Whistle 采样）。
	//
	// 它放在 go-v1 之下而不是单独命名空间：personal 数据仍然属于 w2x 的状态，distribution
	// 只是不读不写它。这样删除/搬迁 Go 状态时 personal 数据跟着一起走，不会变成没有归属的残留。
	personalDirName = "personal"
	// personalFeedbackDirName 存放本地 feedback 条目。
	personalFeedbackDirName = "feedback"
	// personalRegexDirName 存放正则专项统计。
	personalRegexDirName = "regex"
	// personalWhistleDirName 存放 Whistle 运行期资源采样。
	personalWhistleDirName = "whistle"

	// sessionDiagnosticsDirName 是 Session 目录下两版共有的诊断日志子目录名。
	//
	// 它是 Session 目录的已知内容：随 Session 生命周期保留，并由 `session kill` 的 state 批次一起删除。
	sessionDiagnosticsDirName = "diagnostics"

	// observersDirName 是观察命令运行期状态文件的根，位于 runtime/ 之下。
	observersDirName = "observers"
	// lockArtifactsDirName 是锁回收的 staging/隔离区，和 canonical 锁目录同级但独立。
	lockArtifactsDirName = ".artifacts"
	// lockGatesDirName 是跨进程排队闸门目录，和 canonical 锁目录同级但独立。
	//
	// 闸门是普通文件而不是目录：它只承载 flock，不含 owner/证据，因此不能与 `.artifacts/` 混放——
	// 那个目录的枚举只接受 `<uuid>.(pending|quarantine)`，多一个文件就会被判成
	// SESSION_LOCK_ARTIFACT_LIMIT。
	lockGatesDirName = ".gates"
	// lockOwnerFileName 是每把锁（或其 artifact）内部唯一的 owner 文件名。
	lockOwnerFileName = "owner.json"
)

// Paths 是 <HOME>/.w2x/go-v1 的纯路径布局。
//
// 它只在构造时校验绝对路径，不访问文件系统；所有动态段必须经过语法校验后再拼成直接子路径，
// 避免调用方拼出路径穿越。需要真正创建目录时显式调用 EnsureRoot 或本包的 Ensure* 函数。
type Paths struct {
	home string
	base string
	root string
}

// NewPaths 由调用方注入的 HOME 解析状态根。
//
// home 必须是绝对路径且不能是文件系统根；它允许本身是符号链接（例如 macOS 的临时目录），因此本函数
// 不做 realpath，也不读取真实用户目录。
func NewPaths(home string) (Paths, error) {
	if home == "" {
		return Paths{}, errors.New("storage: home must not be empty")
	}
	if !filepath.IsAbs(home) {
		return Paths{}, errors.New("storage: home must be absolute")
	}
	cleanHome := filepath.Clean(home)
	if cleanHome == string(filepath.Separator) {
		return Paths{}, errors.New("storage: home must not be the filesystem root")
	}
	base := filepath.Join(cleanHome, baseDirName)
	return Paths{home: cleanHome, base: base, root: filepath.Join(base, namespaceDirName)}, nil
}

// Home 返回注入的 HOME，供调用方在同一路径上做别的安全校验。
func (p Paths) Home() string { return p.home }

// Base 返回 <HOME>/.w2x。
func (p Paths) Base() string { return p.base }

// Root 返回 <HOME>/.w2x/go-v1。
func (p Paths) Root() string { return p.root }

// SessionsRoot 返回每个 Session 的归属根目录。
func (p Paths) SessionsRoot() string { return filepath.Join(p.root, sessionsDirName) }

// SessionDirectory 返回某个 Session 的目录 `sessions/<uuid>`。
//
// sessionID 先做 UUID 语法校验再拼成直接子路径，避免调用方拼出路径穿越；目录是否存在由调用方
// lstat 判断，本函数不访问文件系统。
func (p Paths) SessionDirectory(sessionID string) (string, error) {
	if !IsUUIDv4(sessionID) {
		return "", errors.New("storage: invalid session id")
	}
	return directChild(p.SessionsRoot(), sessionID)
}

// SessionDiagnosticsDirectory 返回 `<sessions>/<uuid>/diagnostics`。
//
// 两版构建都有这个目录（ADR 0020 R36）；这里只给路径，不创建目录，也不判断 flavor。
func (p Paths) SessionDiagnosticsDirectory(sessionID string) (string, error) {
	directory, err := p.SessionDirectory(sessionID)
	if err != nil {
		return "", err
	}
	return directChild(directory, sessionDiagnosticsDirName)
}

// SessionDiagnosticsDirectoryName 返回 Session 目录下诊断子目录的固定 basename。
//
// `session kill` 的 state 目录校验需要认识它：诊断日志是 Session 的已知内容，随 Session 一起删除；
// 其他未知内容仍然 fail closed。
func SessionDiagnosticsDirectoryName() string { return sessionDiagnosticsDirName }

// NamesRoot 返回 session name 索引目录。
func (p Paths) NamesRoot() string { return filepath.Join(p.root, namesDirName) }

// WorkspacesRoot 返回 workspace 绑定目录。
func (p Paths) WorkspacesRoot() string { return filepath.Join(p.root, workspacesDirName) }

// WorkspaceDirectory 返回某个 workspace hash 的专属绑定目录。
//
// hash 必须是 64 位小写 hex；动态段先做语法校验再拼成直接子路径，避免调用方拼出路径穿越。
func (p Paths) WorkspaceDirectory(hash string) (string, error) {
	if !isDigestHex(hash) {
		return "", errors.New("storage: invalid workspace hash")
	}
	return directChild(p.WorkspacesRoot(), hash)
}

// WorkspaceBindingFile 返回 `<workspaces>/<hash>/attachment.json`。
func (p Paths) WorkspaceBindingFile(hash string) (string, error) {
	directory, err := p.WorkspaceDirectory(hash)
	if err != nil {
		return "", err
	}
	return directChild(directory, workspaceBindingFileName)
}

// TransactionsRoot 返回 attachment epoch/journal 目录。
func (p Paths) TransactionsRoot() string { return filepath.Join(p.root, transactionsDirName) }

// AttachmentEpochFile 返回 attachment seqlock 文件路径。
func (p Paths) AttachmentEpochFile() string {
	return filepath.Join(p.TransactionsRoot(), attachmentEpochFileName)
}

// AttachmentJournalFile 返回 attachment write-ahead journal 路径。
func (p Paths) AttachmentJournalFile() string {
	return filepath.Join(p.TransactionsRoot(), attachmentJournalFileName)
}

// LocksRoot 返回 mutation 锁目录；它必须与 session 数据分开，这样删除 session 数据不会顺带删掉仍被持有的锁。
func (p Paths) LocksRoot() string { return filepath.Join(p.root, locksDirName) }

// OperationsRoot 返回长操作记账目录。
func (p Paths) OperationsRoot() string { return filepath.Join(p.root, operationsDirName) }

// ReceiptsRoot 返回回执目录。
func (p Paths) ReceiptsRoot() string { return filepath.Join(p.root, receiptsDirName) }

// RuntimeRoot 返回运行期临时数据目录（starting metadata、生成配置等）。
func (p Paths) RuntimeRoot() string { return filepath.Join(p.root, runtimeDirName) }

// PersonalRoot 返回 personal 产物的本地数据根（`go-v1/personal`）。
//
// 只有带 `personal` build tag 的产物才允许读写这个目录；本函数只给路径，不创建目录，也不判断当前
// flavor——flavor 判定属于调用方的编译期责任，storage 不读环境或构建信息。
func (p Paths) PersonalRoot() string { return filepath.Join(p.root, personalDirName) }

// PersonalFeedbackDir 返回本地 feedback 目录（`go-v1/personal/feedback`）。
func (p Paths) PersonalFeedbackDir() string {
	return filepath.Join(p.PersonalRoot(), personalFeedbackDirName)
}

// PersonalRegexDir 返回正则专项统计目录（`go-v1/personal/regex`）。
func (p Paths) PersonalRegexDir() string {
	return filepath.Join(p.PersonalRoot(), personalRegexDirName)
}

// PersonalWhistleDir 返回 Whistle 资源采样目录（`go-v1/personal/whistle`）。
func (p Paths) PersonalWhistleDir() string {
	return filepath.Join(p.PersonalRoot(), personalWhistleDirName)
}

// ObserversRoot 返回观察命令运行期状态文件的根目录（`runtime/observers`）。
//
// 它位于 runtime 之下，因此 `session kill` 的 runtime 批次天然覆盖它；这里只给路径，不创建目录。
func (p Paths) ObserversRoot() string { return filepath.Join(p.RuntimeRoot(), observersDirName) }

// ObserversDirectory 返回某个 Session 的观察者状态目录。
//
// sessionID 先做 UUID 语法校验再拼成直接子路径，避免调用方拼出路径穿越；目录本身是否存由调用方
// lstat 判断。观察者只在这一级目录里放 `<observationId>.json` 普通文件。
func (p Paths) ObserversDirectory(sessionID string) (string, error) {
	if !IsUUIDv4(sessionID) {
		return "", errors.New("storage: invalid session id")
	}
	return directChild(p.ObserversRoot(), sessionID)
}

// ObserversFile 返回一个观察者的状态文件路径。
//
// observationId 必须是 UUID v4（观察命令自己生成的不透明 ID），文件名固定为 `<id>.json`。
func (p Paths) ObserversFile(sessionID, observationID string) (string, error) {
	if !IsUUIDv4(observationID) {
		return "", errors.New("storage: invalid observation id")
	}
	directory, err := p.ObserversDirectory(sessionID)
	if err != nil {
		return "", err
	}
	return directChild(directory, observationID+".json")
}

// EnsureRoot 创建并校验 <HOME>/.w2x 与 go-v1 两级 owned 目录。
//
// HOME 本身属于调用方环境，允许是符号链接；从 .w2x 起的两级都是 w2x owned 路径，必须是真实目录，
// 权限收敛为 0700。任何一级是符号链接或类型不对都会失败，且不会沿链接写入。
func (p Paths) EnsureRoot() error {
	return EnsurePrivateDirectoryChain(p.home, baseDirName, namespaceDirName)
}

// LockDirectory 返回 canonical 锁目录。
//
// resource 先做封闭枚举与动态段语法校验；owner reader 会用同一函数做反向一致性校验，因此锁路径与
// owner wire schema 里的 resource 必须能互相推导。
func (p Paths) LockDirectory(r LockResource) (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	switch r.Kind {
	case LockResourceProfile:
		return directChild(p.LocksRoot(), "profile-"+r.Name+".lock")
	case LockResourceSession:
		return directChild(p.LocksRoot(), "session-"+r.SessionID+".lock")
	case LockResourceSessionName:
		return directChild(p.LocksRoot(), "session-name-"+r.Name+".lock")
	case LockResourceAttachments:
		return directChild(p.LocksRoot(), "attachments.lock")
	case LockResourceKillAudit:
		return directChild(p.LocksRoot(), "kill-audit.lock")
	case LockResourceFeedbackBudget:
		return directChild(p.LocksRoot(), "feedback-budget.lock")
	}
	return "", errors.New("storage: unknown lock resource kind")
}

// LockOwnerFile 返回 canonical 锁目录里的 owner 文件路径。
func (p Paths) LockOwnerFile(r LockResource) (string, error) {
	dir, err := p.LockDirectory(r)
	if err != nil {
		return "", err
	}
	return directChild(dir, lockOwnerFileName)
}

// LockOwnerFileName 返回 owner 文件 basename；artifact 目录里的 owner 用同一个名字。
func LockOwnerFileName() string { return lockOwnerFileName }

// LockArtifactsRoot 返回锁回收的 staging/隔离区根目录。
func (p Paths) LockArtifactsRoot() string { return filepath.Join(p.LocksRoot(), lockArtifactsDirName) }

// LockGatesRoot 返回跨进程排队闸门目录（`locks/.gates`）。
//
// 目录在第一次获取锁时创建为 0700 owned 目录；只放空文件，不承载任何 owner/证据。
func (p Paths) LockGatesRoot() string { return filepath.Join(p.LocksRoot(), lockGatesDirName) }

// LockGateFile 返回某个 resource 专属的排队闸门文件路径。
//
// 文件名的动态段与 artifact 目录一样是 canonical resource JSON 的 SHA-256，因此同一个锁的所有进程
// 永远指向同一个 inode，不同 resource 之间互不排队。闸门文件一旦创建就不再删除：unlink 与 flock 存在
// 竞态（先删再建会让两个进程各自锁住不同 inode 并同时进入临界区），所以宁可留下一个 0 字节文件。
func (p Paths) LockGateFile(r LockResource) (string, error) {
	canonical, err := r.MarshalJSON()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return directChild(p.LockGatesRoot(), hex.EncodeToString(sum[:])+".gate")
}

// LockArtifactDirectory 返回某个 resource 专属的 artifact 目录。
//
// 目录名是 canonical resource JSON 的 SHA-256，这样同一个锁的 pending/quarantine 竞争都在同一目录里，
// 不会和别的 resource 的 artifact 互相干扰。
func (p Paths) LockArtifactDirectory(r LockResource) (string, error) {
	canonical, err := r.MarshalJSON()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return directChild(p.LockArtifactsRoot(), hex.EncodeToString(sum[:]))
}

// LockArtifactPath 返回 `<artifact 目录>/<name>`；name 必须是 `<uuid v4>.(pending|quarantine)`。
func (p Paths) LockArtifactPath(r LockResource, name string) (string, error) {
	if !IsLockArtifactName(name) {
		return "", errors.New("storage: invalid lock artifact name")
	}
	dir, err := p.LockArtifactDirectory(r)
	if err != nil {
		return "", err
	}
	return directChild(dir, name)
}

// ParseLockDirectoryName 把 canonical 锁目录 basename 反解成 resource。
//
// 它用于校验锁目录与 owner.resource 互相一致；无法反解的目录名返回 false，调用方应按非法状态处理。
func ParseLockDirectoryName(name string) (LockResource, bool) {
	if len(name) == len("profile-")+64+len(".lock") && name[:8] == "profile-" && name[len(name)-5:] == ".lock" {
		digest := name[8 : len(name)-5]
		if isDigestHex(digest) {
			return LockResource{Kind: LockResourceProfile, Name: digest}, true
		}
	}
	const nameLockPrefix = "session-name-"
	const sessionLockPrefix = "session-"
	const lockSuffix = ".lock"
	// 先判 session-name-，否则会被 session- 前缀吃掉。
	if len(name) > len(nameLockPrefix)+len(lockSuffix) &&
		name[:len(nameLockPrefix)] == nameLockPrefix && name[len(name)-len(lockSuffix):] == lockSuffix {
		sessionName := name[len(nameLockPrefix) : len(name)-len(lockSuffix)]
		if isSessionName(sessionName) {
			return SessionNameLockResource(sessionName), true
		}
	}
	if len(name) > len(sessionLockPrefix)+len(lockSuffix) &&
		name[:len(sessionLockPrefix)] == sessionLockPrefix && name[len(name)-len(lockSuffix):] == lockSuffix {
		sessionID := name[len(sessionLockPrefix) : len(name)-len(lockSuffix)]
		if IsUUIDv4(sessionID) {
			return SessionLockResource(sessionID), true
		}
	}
	switch name {
	case "attachments.lock":
		return AttachmentsLockResource(), true
	case "kill-audit.lock":
		return KillAuditLockResource(), true
	case "feedback-budget.lock":
		return FeedbackBudgetLockResource(), true
	}
	return LockResource{}, false
}

// directChild 只接受 parent 的直接子路径，拒绝 `..`、绝对 basename 和任何分隔符拼接。
func directChild(parent, base string) (string, error) {
	if base == "" || base == "." || base == ".." || filepath.IsAbs(base) {
		return "", fmt.Errorf("storage: invalid path segment %q", base)
	}
	candidate := filepath.Join(parent, base)
	if filepath.Dir(candidate) != filepath.Clean(parent) || filepath.Base(candidate) != base {
		return "", fmt.Errorf("storage: %q is not a direct child of %q", base, parent)
	}
	return candidate, nil
}

// isDigestHex 判断字符串是否为 64 位小写 hex（workspace hash / state digest 的通用语法）。
func isDigestHex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for index := 0; index < len(value); index++ {
		c := value[index]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsDigestHex 暴露 digest 语法校验，供 workspace/binding 与 journal 编码复用同一份实现。
func IsDigestHex(value string) bool { return isDigestHex(value) }
