// Package attach 实现 workspace attachment 的事务与命令用例。
//
// 职责边界：
//   - bounded exact-final 事务：`attachments lock → sorted session locks`、epoch seqlock、
//     create-if-absent journal、final state/binding replay 与崩溃收敛；
//   - `session attach` / `session detach`：目标 lifecycle 准入、幂等 fast path、容量与 orphan
//     回收、结果形状与 warnings；
//   - `session new` 的初始 attachment 提交与 name/marker 收尾（同一 finalizer 供显式 attach 复用）；
//   - `session kill` 的 binding 证明（fast path + bounded flat scan）与 detach-all 批次。
//
// 不负责：命令解析与终端输出（internal/commands/session）、session state 编解码与锁实现
// （internal/session、internal/storage/lock）、workspace 文件布局（internal/session/workspace）、
// 进程所有权与删除（internal/session/kill）。事务临界区内不做 HTTP、进程等待或全量 workspace 扫描。
package attach

import (
	"errors"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 本包对外发布或复用的稳定错误码。
const (
	// CodeBusy 表示目标处于过渡 lifecycle，attach 不顺带收敛它。
	CodeBusy = "SESSION_BUSY"
	// CodeNeedsRecovery 表示目标 needs-recovery，必须先收敛。
	CodeNeedsRecovery = "SESSION_NEEDS_RECOVERY"
	// CodeCreationCommitPending 表示 initial `session new` 的 attachment/name 收尾尚未完成。
	CodeCreationCommitPending = "SESSION_CREATION_COMMIT_PENDING"
	// CodeCreationCommitConflict 表示 marker 在收尾期间被其它 writer 改写。
	CodeCreationCommitConflict = "SESSION_CREATION_COMMIT_CONFLICT"
	// CodeAutoAttachFailed 表示 Session 已健康 running，但初始 attachment 无法完成。
	CodeAutoAttachFailed = "SESSION_AUTO_ATTACH_FAILED"
	// CodeAttachmentLimitReached 表示目标 Session 的 16 条正常上限已满。
	CodeAttachmentLimitReached = "SESSION_ATTACHMENT_LIMIT_REACHED"
	// CodeTransactionIncomplete 表示 journal 已发布但 final state/binding 未能收敛。
	CodeTransactionIncomplete = "SESSION_ATTACHMENT_TRANSACTION_INCOMPLETE"
	// CodeRecoveryLimit 是 attachment 恢复硬上限（与 workspace 包一致）。
	CodeRecoveryLimit = workspace.CodeRecoveryLimit
	// CodeRecoveryFailed 表示 epoch/journal 组合无法解释。
	CodeRecoveryFailed = workspace.CodeRecoveryFailed
	// CodeRecoveryRequired 表示只读快照不稳定，需要先收敛事务。
	CodeRecoveryRequired = workspace.CodeRecoveryRequired
	// CodeEpochExhausted 表示 seqlock 无法继续推进。
	CodeEpochExhausted = "SESSION_ATTACHMENT_EPOCH_EXHAUSTED"
	// CodeBindingCorrupt 表示 forward/reverse binding 不一致或不安全。
	CodeBindingCorrupt = workspace.CodeBindingCorrupt
	// CodeWorkspaceUnavailable 表示当前工作目录不可用。
	CodeWorkspaceUnavailable = workspace.CodeUnavailable
	// CodeWorkspacePathTooLong 表示 workspace 路径超过 4096 bytes。
	CodeWorkspacePathTooLong = workspace.CodePathTooLong
	// CodeScanTimeout 表示 kill 的 bounded scan 超时。
	CodeScanTimeout = workspace.CodeScanTimeout
	// CodeLockReleaseFailed 与 lock 包的释放失败码一致。
	CodeLockReleaseFailed = lock.CodeReleaseFailed
	// CodeCancelled 与框架的取消错误码一致。
	CodeCancelled = protocol.CodeCancelled
)

// 成功路径 warning 的稳定 code。
const (
	// WarningAttachmentRecovered 表示本次调用收敛了上一条 attachment 事务。
	WarningAttachmentRecovered = "SESSION_ATTACHMENT_RECOVERED"
	// WarningTransactionRecovered 表示本次事务在写入失败后于同一次调用内收敛。
	WarningTransactionRecovered = "SESSION_ATTACHMENT_TRANSACTION_RECOVERED"
	// WarningOrphansRemoved 表示容量回收删除了 workspace 路径已不存在的绑定。
	WarningOrphansRemoved = "SESSION_ORPHAN_ATTACHMENTS_REMOVED"
	// WarningAncestorAttachment 表示更新的是祖先目录的绑定。
	WarningAncestorAttachment = "SESSION_ANCESTOR_ATTACHMENT_UPDATED"
	// WarningParentAttachmentActive 表示 detach 后当前目录继承了祖先绑定。
	WarningParentAttachmentActive = "SESSION_PARENT_ATTACHMENT_ACTIVE"
	// WarningNotAttached 表示 detach 没有找到任何绑定（幂等成功）。
	WarningNotAttached = "SESSION_NOT_ATTACHED"
	// WarningBindingsRecovered 表示 kill 通过 bounded flat scan 补全了 binding 证明。
	WarningBindingsRecovered = "SESSION_BINDINGS_RECOVERED"
	// WarningLockReleaseFailed 表示 mutation 已完成，但锁没有确认释放。
	WarningLockReleaseFailed = lock.CodeReleaseFailed
)

// Locks 是 mutation 锁端口（与其它 session 命令共用同一实现）。
type Locks = provision.Locks

// Registry 是事务日志持久化端口。ConfirmJournal 必须精确读回并确认目录同步，不能只比较正文。
// 文件实现由 workspace.Registry 提供；coordinator 不接触临时文件。
type Registry interface {
	Observe() (workspace.Observation, error)
	ReadJournal() (*workspace.Journal, []byte, error)
	WriteEpochGuarded(workspace.Epoch, bool, func() error) error
	CreateJournalGuarded(workspace.Journal, func() error) error
	ConfirmJournal(workspace.Journal, func() error) error
	RemoveJournal() error
}

// Deps 是 attachment 事务与用例的全部外部依赖。
//
// 必填：Paths、Repository、Locks、Bindings、Registry、Identity。其余字段为零值时补生产默认值。
// 本包不读环境变量、不读系统时间、不直接访问进程。
type Deps struct {
	// Paths 是 <HOME>/.w2x/go-v1 布局。
	Paths storage.Paths
	// Repository 是 session state 与 name 索引的持久化入口。
	Repository *session.Repository
	// Locks 是 mutation 锁端口。
	Locks Locks
	// Bindings 是 forward binding 仓库。
	Bindings *workspace.Repository
	// Registry 是 epoch/journal 文件入口。
	Registry Registry
	// Identity 解析当前 workspace（OS cwd + realpath）。
	Identity workspace.Identity
	// Clock 提供 state 时间戳；默认系统时钟。
	Clock session.Clock
	// NewUUID 生成 lowercase UUID v4；默认 session.NewUUIDv4。
	NewUUID func() (string, error)
}

// Service 是 attachment 子系统对外的唯一入口。
type Service struct {
	deps        Deps
	coordinator *Coordinator
	discovery   *workspace.Discovery
}

// NewService 校验必填依赖并补齐默认实现。
func NewService(deps Deps) (*Service, error) {
	if deps.Paths.Root() == "" {
		return nil, errors.New("attach: storage paths are required")
	}
	if deps.Repository == nil {
		return nil, errors.New("attach: state repository is required")
	}
	if deps.Locks == nil {
		return nil, errors.New("attach: locks are required")
	}
	if deps.Bindings == nil {
		return nil, errors.New("attach: workspace binding repository is required")
	}
	if deps.Registry == nil {
		return nil, errors.New("attach: attachment registry is required")
	}
	if deps.Identity == nil {
		deps.Identity = workspace.OSIdentity{}
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	if deps.NewUUID == nil {
		deps.NewUUID = session.NewUUIDv4
	}
	discovery, err := workspace.NewDiscovery(deps.Identity, deps.Bindings, deps.Registry)
	if err != nil {
		return nil, err
	}
	return &Service{deps: deps, coordinator: &Coordinator{deps: deps}, discovery: discovery}, nil
}

// Reconcile 收敛既有 pending journal；没有 pending 时返回 false。
func (s *Service) Reconcile(operationID string) (bool, error) {
	return s.coordinator.Reconcile(operationID)
}

// PendingInvolves 判断 pending transaction 是否涉及某个 Session。
//
// lifecycle 命令在持有 session 锁后用它决定是否需要释放并先做 reconcile。
func (s *Service) PendingInvolves(sessionID string) (bool, error) {
	return s.coordinator.PendingInvolves(sessionID)
}

// newOperationID 生成事务 operation。
func (s *Service) newOperationID() (string, error) {
	value, err := s.deps.NewUUID()
	if err != nil {
		return "", protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Attachment operation ID could not be generated", nil)
	}
	return value, nil
}

// now 返回 canonical 时间串。
func (s *Service) now() string { return session.FormatTimestamp(s.deps.Clock.Now()) }

// readRequired 读取必需存在的 state。
func (s *Service) readRequired(sessionID string) (session.State, error) {
	state, err := s.deps.Repository.ReadState(sessionID)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, protocol.NewError(protocol.CategoryOperational, session.CodeNotFound,
			"Session was not found", protocol.Object{"sessionId": sessionID})
	}
	return state, nil
}

// assertAttachLifecycle 校验 attach/detach 允许的 lifecycle。
//
// attach 只接受 running/stopped；detach 也只用它校验 reverse 指向的目标仍然可解释。过渡态
// 返回 SESSION_BUSY（不代为收敛），needs-recovery 返回 SESSION_NEEDS_RECOVERY。
func assertAttachLifecycle(state session.State) error {
	meta := state.Identity()
	if state.Lifecycle() == session.StatusNeedsRecovery {
		return protocol.NewError(protocol.CategoryOperational, CodeNeedsRecovery,
			"Session requires recovery before its workspace binding can change",
			protocol.Object{"sessionId": meta.ID, "lifecycle": string(state.Lifecycle())}).
			WithHints(protocol.Hint{
				Code:    "SESSION_RECOVERY_REQUIRED",
				Kind:    protocol.HintRecovery,
				Message: "Complete session recovery (or kill) before attaching this workspace.",
			})
	}
	if state.Lifecycle() != session.StatusRunning && state.Lifecycle() != session.StatusStopped {
		return busyError(meta.ID, string(state.Lifecycle()))
	}
	return nil
}

// assertCreationCommitClear 要求 running Session 没有 pending creation marker。
func assertCreationCommitClear(state session.State) error {
	running, ok := state.(*session.RunningState)
	if !ok || running.CreationCommit == nil {
		return nil
	}
	return creationCommitPendingError(state)
}

// creationCommitPendingError 构造 marker 阻断错误。
func creationCommitPendingError(state session.State) error {
	meta := state.Identity()
	return protocol.NewError(protocol.CategoryOperational, CodeCreationCommitPending,
		"Initial session creation commit must be finalized first",
		protocol.Object{"sessionId": meta.ID, "lifecycle": string(state.Lifecycle())}).
		WithHints(newSessionHint(meta.Name))
}

// busyError 构造过渡 lifecycle 的稳定错误。
func busyError(sessionID, lifecycle string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeBusy,
		"Session is in a transitional lifecycle",
		protocol.Object{"sessionId": sessionID, "lifecycle": lifecycle}).
		WithHints(protocol.Hint{
			Code:    "SESSION_RETRY_LATER",
			Kind:    protocol.HintDiagnostic,
			Message: "Retry after the lifecycle mutation finishes.",
		})
}

// newSessionHint 指向同名 `session new`（唯一能收敛 initial creation 的命令）。
func newSessionHint(name string) protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_RETRY_NEW",
		Kind:    protocol.HintRecovery,
		Message: "Run `session new` with the same name to converge the interrupted creation.",
		Command: protocol.HintCommandOrNil([]string{"session", "new"}, name),
	}
}

// attachRetryHint 指向同一条 attach/detach 命令，供事务未收敛时重试。
func attachRetryHint(path []string, extra ...string) protocol.Hint {
	return protocol.Hint{
		Code:    "SESSION_RETRY_ATTACHMENT",
		Kind:    protocol.HintRecovery,
		Message: "Retry the same command; it continues the published attachment transaction.",
		Command: protocol.HintCommandOrNil(path, extra...),
	}
}

// warning 构造一条 warning，details 为空时不输出。
func warning(code, message string, details protocol.Object) protocol.Warning {
	item := protocol.Warning{Code: code, Message: message}
	if len(details) > 0 {
		item.Details = details
	}
	return item
}

// withinRecoveryCap 校验 32 条恢复硬上限。
func withinRecoveryCap(state session.State) error {
	if len(state.Identity().Attachments) > session.MaxRecoveryAttachments {
		return protocol.NewError(protocol.CategoryOperational, CodeRecoveryLimit,
			"Session attachment recovery exceeds the 32-binding limit", nil)
	}
	return nil
}

// exactReverse 判断 reverse 条目与 forward binding 逐字段一致。
func exactReverse(attachment session.Attachment, binding *workspace.Binding) bool {
	if binding == nil {
		return false
	}
	return attachment.BindingID == binding.BindingID &&
		attachment.WorkspacePath == binding.WorkspacePath &&
		attachment.WorkspaceHash == binding.WorkspaceHash &&
		attachment.AttachedAt == binding.AttachedAt
}

// assertExactReverse 要求 state 恰好包含一条与 binding 完全一致的 reverse 条目。
func assertExactReverse(state session.State, binding *workspace.Binding) error {
	meta := state.Identity()
	if binding == nil || binding.SessionID != meta.ID || binding.SessionName != meta.Name {
		return bindingCorrupt("reverse-target")
	}
	matches := 0
	for _, attachment := range meta.Attachments {
		if exactReverse(attachment, binding) {
			matches++
		}
	}
	if matches != 1 {
		return bindingCorrupt("reverse-membership")
	}
	return nil
}

// bindingCorrupt 构造 binding 不一致错误。
func bindingCorrupt(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeBindingCorrupt,
		"Workspace attachment index is inconsistent", protocol.Object{"reason": reason})
}
