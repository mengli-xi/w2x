package session

import (
	"errors"

	"w2x/internal/protocol"
)

// EnvSession 是目标解析使用的环境变量名。
const EnvSession = "W2X_SESSION"

// SelectorKind 是 selector 的封闭种类。
type SelectorKind string

const (
	// SelectorUUID 表示 selector 是不可变 Session UUID。
	SelectorUUID SelectorKind = "uuid"
	// SelectorName 表示 selector 是 current session name。
	SelectorName SelectorKind = "name"
)

// Selector 是 UUID-or-name 的已校验 selector。
type Selector struct {
	// Kind 决定解析路径：UUID 直接定位 state，name 走索引。
	Kind SelectorKind
	// Value 是原始字符串，不做 trim 或大小写折叠。
	Value string
}

// ValidateSessionName 校验 `session new` 的 name。
//
// 不做 trim、不做大小写折叠、不做隐式修正：任何自动“修正”都会让 Agent 看到的 name 与落盘资源不一致。
func ValidateSessionName(name string) error {
	if ValidSessionName(name) {
		return nil
	}
	if ValidSessionID(name) {
		return protocol.NewError(protocol.CategoryUsage, CodeNameReserved,
			"UUID-shaped values are reserved for immutable session IDs", protocol.Object{"name": name})
	}
	return protocol.NewError(protocol.CategoryUsage, CodeNameInvalid, "Session name is invalid", protocol.Object{
		"name": name, "pattern": "^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$",
	}).WithHints(protocol.Hint{
		Code:    "SESSION_NAME_FORMAT",
		Kind:    protocol.HintDiagnostic,
		Message: "Use 1-64 lowercase letters, digits or hyphens, starting and ending with a letter or digit.",
	})
}

// ValidateSelector 校验 UUID-or-name selector。
//
// 同一个校验用于显式 positional 与 `W2X_SESSION`：两者都不接受空白、前后空格或其它“看起来像”的值，
// 也不回退到下一个来源。
func ValidateSelector(value string) (Selector, error) {
	if ValidSessionID(value) {
		return Selector{Kind: SelectorUUID, Value: value}, nil
	}
	if ValidSessionName(value) {
		return Selector{Kind: SelectorName, Value: value}, nil
	}
	hint := protocol.Hint{
		Code:    "SESSION_SELECTOR_FORMAT",
		Kind:    protocol.HintDiagnostic,
		Message: "Pass either an exact lowercase UUID v4 or an exact session name; values are not trimmed or case-folded.",
	}
	return Selector{}, protocol.NewError(protocol.CategoryUsage, CodeSelectorInvalid,
		"Session selector must be a UUID or current session name", protocol.Object{"selector": value}).WithHints(hint)
}

// TargetSource 表示解析出的目标来自哪个来源。
type TargetSource string

const (
	// TargetSourcePositional 表示目标来自显式 positional selector。
	TargetSourcePositional TargetSource = "positional"
	// TargetSourceEnvironment 表示目标来自 `W2X_SESSION`。
	TargetSourceEnvironment TargetSource = "environment"
	// TargetSourceWorkspace 表示目标来自最近的 workspace attachment。
	TargetSourceWorkspace TargetSource = "workspace"
)

// Target 是目标解析结果。
type Target struct {
	// State 是已通过 schema 与 name 索引交叉校验的 durable state。
	State State
	// Selector 是命中的 selector；workspace 来源时为解析出的 UUID。
	Selector string
	// Source 是来源类别。
	Source TargetSource
}

// EnvLookup 读取一个环境变量；present 为 false 表示未设置。
//
// 目标解析不直接读 os.Getenv：调用方注入的 lookup 让“未设置”和“设置为空串”可区分，也让测试不需要
// 修改真实进程环境。
type EnvLookup func(name string) (value string, present bool)

// NoEnvironment 是“没有设置任何环境变量”的默认实现。
func NoEnvironment(string) (string, bool) { return "", false }

// WorkspaceAttachment 是最近 workspace 绑定的只读投影。
//
// 真实实现属于后续 attachment 包：它需要在 reconcile pending journal 之后给出稳定快照；本包只使用
// 这份快照做交叉校验。
type WorkspaceAttachment struct {
	// BindingID 是绑定 UUID。
	BindingID string
	// SessionID 是绑定指向的 Session UUID。
	SessionID string
	// SessionName 是绑定时的 Session name。
	SessionName string
	// WorkspacePath 是绑定的绝对 workspace 路径。
	WorkspacePath string
	// WorkspaceHash 是 workspace 路径的 SHA-256。
	WorkspaceHash string
	// AttachedAt 是绑定时间。
	AttachedAt string
}

// WorkspaceAttachments 是“最近 workspace attachment”的查询端口。
type WorkspaceAttachments interface {
	// NearestAttachment 返回当前工作目录所属的最近绑定；没有绑定返回 (nil, nil)。
	//
	// 实现应返回 *protocol.Error 表达可公开的失败；其它错误会按 internal 处理。
	NearestAttachment() (*WorkspaceAttachment, error)
}

// NoWorkspaceAttachments 是“永远不会找到 attachment”的默认实现。
//
// 它让目标解析在没有 attachment 包的情况下也可用：省略 selector 且没有 `W2X_SESSION` 时返回
// `SESSION_TARGET_REQUIRED`，而不是猜测一个默认 Session。
type NoWorkspaceAttachments struct{}

// NearestAttachment 总是返回 (nil, nil)。
func (NoWorkspaceAttachments) NearestAttachment() (*WorkspaceAttachment, error) { return nil, nil }

// KillReceiptPhase 是 kill 回执的阶段。
type KillReceiptPhase string

const (
	// KillReceiptPreparedCapacity 表示只预留了容量。
	KillReceiptPreparedCapacity KillReceiptPhase = "prepared-capacity"
	// KillReceiptCommittedKilling 表示 killing 已提交。
	KillReceiptCommittedKilling KillReceiptPhase = "committed-killing"
	// KillReceiptResourcesDeleted 表示资源已删除。
	KillReceiptResourcesDeleted KillReceiptPhase = "resources-deleted"
	// KillReceiptCompleted 表示回执已完成。
	KillReceiptCompleted KillReceiptPhase = "completed"
)

// KillReceipt 是 kill 回执的最小只读投影。
//
// 它只用于把“UUID 已永久删除/正在删除”和“从未存在”区分开，不作为 live session fallback。
type KillReceipt struct {
	// SessionID 是回执对应的不可变 Session UUID。
	SessionID string
	// SessionName 是 kill 时的 session name；只用于同名校验与淘汰，不作为 name 别名回退。
	SessionName string
	// Phase 是回执阶段。
	Phase KillReceiptPhase
	// NameMappingFinalized 表示 name 映射已收尾，可以安全视为永久删除完成。
	NameMappingFinalized bool
}

// KillReceipts 是按 UUID 查询 kill 回执的端口。
type KillReceipts interface {
	// ReadReceipt 返回该 UUID 的回执；没有回执返回 (nil, nil)。
	ReadReceipt(sessionID string) (*KillReceipt, error)
}

// KillReceiptNames 是按 session name 查询未完成 kill 回执的端口。
//
// `session new` 在 name 索引缺失时用它防止新旧 Session 共享未完成的 kill audit：只要存在同名的
// prepared/committed/resources-deleted 回执，就不允许生成新 UUID。它不用于 target resolution——
// kill 的 name selector 只解析 current mapping。
type KillReceiptNames interface {
	// UnfinishedReceiptsByName 返回同名且未完成的回执（调用方只需要“存在即拒绝”，
	// 返回数量受回执账本自身的有界淘汰约束）。
	UnfinishedReceiptsByName(name string) ([]KillReceipt, error)
}

// NoKillReceipts 是“永远没有回执”的默认实现。
//
// kill 回执存储属于 kill 包；在它落地之前，找不到 state 的 UUID 一律按 `SESSION_NOT_FOUND` 处理，
// 不猜测是否曾被删除。
type NoKillReceipts struct{}

// ReadReceipt 总是返回 (nil, nil)。
func (NoKillReceipts) ReadReceipt(string) (*KillReceipt, error) { return nil, nil }

// UnfinishedReceiptsByName 总是返回空。
func (NoKillReceipts) UnfinishedReceiptsByName(string) ([]KillReceipt, error) { return nil, nil }

// ResolverOptions 是目标解析的依赖注入点。
type ResolverOptions struct {
	// Repository 必填。
	Repository *Repository
	// Environment 默认 NoEnvironment。
	Environment EnvLookup
	// Workspaces 默认 NoWorkspaceAttachments。
	Workspaces WorkspaceAttachments
	// Receipts 默认 NoKillReceipts。
	Receipts KillReceipts
}

// Resolver 实现目标解析优先级：显式 positional > `W2X_SESSION` > 最近 workspace attachment。
//
// 它只读 state/索引，不启动或修复任何东西；非法显式目标不会回退到环境变量，非法 `W2X_SESSION` 也不会
// 回退到 workspace。
type Resolver struct {
	repository  *Repository
	environment EnvLookup
	workspaces  WorkspaceAttachments
	receipts    KillReceipts
}

// NewResolver 构造解析器。
func NewResolver(options ResolverOptions) (*Resolver, error) {
	if options.Repository == nil {
		return nil, errors.New("session: repository is required")
	}
	environment := options.Environment
	if environment == nil {
		environment = NoEnvironment
	}
	workspaces := options.Workspaces
	if workspaces == nil {
		workspaces = NoWorkspaceAttachments{}
	}
	receipts := options.Receipts
	if receipts == nil {
		receipts = NoKillReceipts{}
	}
	return &Resolver{repository: options.Repository, environment: environment, workspaces: workspaces, receipts: receipts}, nil
}

// Resolve 解析目标。explicit 为 nil 表示命令没有给出 positional selector。
func (r *Resolver) Resolve(explicit *string) (*Target, error) {
	if explicit != nil {
		return r.resolveSelector(*explicit, TargetSourcePositional)
	}
	if value, present := r.environment(EnvSession); present {
		// 环境变量存在即视为用户显式指定：空白或非法值直接报 usage error，不回退到 workspace。
		return r.resolveSelector(value, TargetSourceEnvironment)
	}
	return r.resolveWorkspace()
}

// resolveSelector 解析一个显式 selector。
func (r *Resolver) resolveSelector(value string, source TargetSource) (*Target, error) {
	selector, err := ValidateSelector(value)
	if err != nil {
		return nil, err
	}
	switch selector.Kind {
	case SelectorUUID:
		state, err := r.repository.ReadState(selector.Value)
		if err != nil {
			return nil, err
		}
		if state == nil {
			return nil, r.missingUUIDError(selector.Value)
		}
		if err := r.assertNameIndexConsistent(state); err != nil {
			return nil, err
		}
		return &Target{State: state, Selector: selector.Value, Source: source}, nil
	case SelectorName:
		state, err := r.resolveName(selector.Value)
		if err != nil {
			return nil, err
		}
		return &Target{State: state, Selector: selector.Value, Source: source}, nil
	default:
		return nil, unsupportedSelectorKindError(value)
	}
}

// resolveName 通过 name 索引解析。
func (r *Resolver) resolveName(name string) (State, error) {
	record, err := r.repository.ReadNameRecord(name)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, notFoundError(name)
	}
	state, err := r.repository.ReadState(record.SessionID)
	if err != nil {
		return nil, err
	}
	if state == nil {
		if record.Phase == NamePhaseReserved {
			// reservation 存在但初始 state 还没发布：创建窗口，不是 kill 造成的损坏。
			return nil, protocol.NewError(protocol.CategoryOperational, CodeCreationInProgress,
				"Session creation is still publishing its initial state", protocol.Object{"sessionId": record.SessionID})
		}
		return nil, nameIndexCorruptError(name, "active-record-without-state")
	}
	if err := crossCheckNameRecord(state, record); err != nil {
		return nil, err
	}
	return state, nil
}

// missingUUIDError 区分“从未存在”“已永久删除”“正在删除”。
func (r *Resolver) missingUUIDError(sessionID string) error {
	receipt, err := r.receipts.ReadReceipt(sessionID)
	if err != nil {
		return protocol.FromError(err)
	}
	return MissingSessionError(sessionID, receipt)
}

// MissingSessionError 把“按 UUID 找不到 state”折算成稳定错误。
//
// 三态区分是目标解析与观察命令共用的语义：只有已完成且 name 映射已收尾的 kill 回执才算
// `SESSION_ALREADY_KILLED`；未完成回执是 `SESSION_KILL_IN_PROGRESS`；没有回执才是
// `SESSION_NOT_FOUND`。观察入口（观察期间 Session 的 state 文件消失）必须与 `session status` 给出
// 同一个结论，所以这段判断不能各写一份。
func MissingSessionError(sessionID string, receipt *KillReceipt) error {
	if receipt != nil {
		if receipt.Phase == KillReceiptCompleted && receipt.NameMappingFinalized {
			return protocol.NewError(protocol.CategoryOperational, CodeAlreadyKilled,
				"Session was permanently deleted", protocol.Object{"sessionId": sessionID})
		}
		// completed 但 name 映射未收尾也仍在收尾阶段，同样不允许被当成“不存在”。
		return protocol.NewError(protocol.CategoryOperational, CodeKillInProgress,
			"Session kill is in progress", protocol.Object{"sessionId": sessionID})
	}
	return notFoundError(sessionID)
}

// resolveWorkspace 通过最近的 workspace attachment 解析。
func (r *Resolver) resolveWorkspace() (*Target, error) {
	attachment, err := r.workspaces.NearestAttachment()
	if err != nil {
		return nil, protocol.FromError(err)
	}
	if attachment == nil {
		return nil, protocol.NewError(protocol.CategoryOperational, CodeTargetRequired,
			"No session target was provided or attached", nil).
			WithHints(protocol.Hint{
				Code:    "SESSION_TARGET_SELECT",
				Kind:    protocol.HintNextStep,
				Message: "Pass a session UUID or name, or set W2X_SESSION, or attach the workspace to a session.",
			})
	}
	state, err := r.repository.ReadState(attachment.SessionID)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, protocol.NewError(protocol.CategoryOperational, CodeWorkspaceBindingCorrupt,
			"Workspace binding is inconsistent with its target session", protocol.Object{"bindingId": attachment.BindingID})
	}
	if !attachmentMatchesState(*attachment, state) {
		return nil, protocol.NewError(protocol.CategoryOperational, CodeWorkspaceBindingCorrupt,
			"Workspace binding is inconsistent with its target session", protocol.Object{"bindingId": attachment.BindingID})
	}
	return &Target{State: state, Selector: attachment.SessionID, Source: TargetSourceWorkspace}, nil
}

// assertNameIndexConsistent 校验 state 的 name 索引仍然指向它。
func (r *Resolver) assertNameIndexConsistent(state State) error {
	meta := state.Identity()
	record, err := r.repository.ReadNameRecord(meta.Name)
	if err != nil {
		return err
	}
	if record == nil || record.SessionID != meta.ID || record.CreationOperationID != meta.CreationOperationID {
		return nameIndexCorruptError(meta.Name, "state-name-mismatch")
	}
	return nil
}

// attachmentMatchesState 校验 workspace 绑定与 state 的 attachments 反向索引一致。
//
// 绑定必须同时命中 id/name 与一条完整的 attachment 记录：只比较 UUID 会让“绑定被改写但 state 未更新”
// 的损坏状态被当成有效目标。
func attachmentMatchesState(attachment WorkspaceAttachment, state State) bool {
	meta := state.Identity()
	if attachment.SessionID != meta.ID || attachment.SessionName != meta.Name {
		return false
	}
	matches := 0
	for _, entry := range meta.Attachments {
		if entry.BindingID == attachment.BindingID &&
			entry.WorkspacePath == attachment.WorkspacePath &&
			entry.WorkspaceHash == attachment.WorkspaceHash &&
			entry.AttachedAt == attachment.AttachedAt {
			matches++
		}
	}
	return matches == 1
}

// notFoundError 构造“目标不存在”的错误。
func notFoundError(selector string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeNotFound, "Session was not found",
		protocol.Object{"selector": selector})
}

// unsupportedSelectorKindError 只在 selector 种类无法识别时返回错误。
//
// 正常情况下不可达：ValidateSelector 只产生 uuid/name 两种 kind。保留显式分支是为了让新增 kind 时
// 编译器与测试都能发现遗漏，而不是静默回退到 workspace。
func unsupportedSelectorKindError(value string) error {
	return protocol.NewError(protocol.CategoryInternal, CodeSelectorInvalid,
		"Session selector kind is not supported", protocol.Object{"selector": value})
}
