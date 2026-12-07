package workspace

import (
	"bytes"
	"encoding/json"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// EpochSchemaVersion 是 attachment seqlock 唯一的 schema 版本。
const EpochSchemaVersion = 1

// JournalSchemaVersion 是 attachment journal 唯一的 schema 版本。
const JournalSchemaVersion = 1

// 事务批次上限：与契约 §4.2 一致。它们必须在构造 JSON 之前生效。
const (
	// MaxJournalSessions 是单个 journal 允许携带的 session final state 数量。
	MaxJournalSessions = 2
	// MaxJournalBindings 是单个 journal 允许携带的 binding 变更数量。
	MaxJournalBindings = 32
)

// EpochPhase 是 seqlock 的封闭阶段。
type EpochPhase string

const (
	// PhaseStable 表示稳定 epoch（偶数，无 operation）。
	PhaseStable EpochPhase = "stable"
	// PhaseMutating 表示事务进行中（奇数，携带 operationId）。
	PhaseMutating EpochPhase = "mutating"
)

// MaxSafeEpoch 是 seqlock 允许推进到的最大整数。
//
// 它对应 JavaScript 的 Number.MAX_SAFE_INTEGER：超过后无法再以“+1/+2”表达奇偶推进，
// 必须显式报 SESSION_ATTACHMENT_EPOCH_EXHAUSTED，而不是溢出成负数继续写。
const MaxSafeEpoch = int64(1)<<53 - 1

// Epoch 是 `transactions/attachment-epoch.json` 的精确内容。
//
// 字段顺序即 canonical JSON 顺序；stable 必须偶数且 operationId 为 null，mutating 必须奇数
// 且携带 operationId——两者组合错误表示写序被破坏，不能靠猜修复。
type Epoch struct {
	// SchemaVersion 固定为 1。
	SchemaVersion int `json:"schemaVersion"`
	// Epoch 是单调递增的 seqlock 值。
	Epoch int64 `json:"epoch"`
	// Phase 是 stable 或 mutating。
	Phase EpochPhase `json:"phase"`
	// OperationID 只在 mutating 阶段有效。
	OperationID *string `json:"operationId"`
}

// Validate 校验 epoch 的 schema 与奇偶/operation 组合。
func (e Epoch) Validate() error {
	if e.SchemaVersion != EpochSchemaVersion || e.Epoch < 0 || e.Epoch > MaxSafeEpoch {
		return protocolRecoveryFailed("epoch-range")
	}
	switch e.Phase {
	case PhaseStable:
		if e.Epoch%2 != 0 || e.OperationID != nil {
			return protocolRecoveryFailed("epoch-stable-shape")
		}
	case PhaseMutating:
		if e.Epoch%2 != 1 || e.OperationID == nil || !session.ValidSessionID(*e.OperationID) {
			return protocolRecoveryFailed("epoch-mutating-shape")
		}
	default:
		return protocolRecoveryFailed("epoch-phase")
	}
	return nil
}

// StableEpoch 构造一个 stable epoch 期望值。
func StableEpoch(value int64) Epoch {
	return Epoch{SchemaVersion: EpochSchemaVersion, Epoch: value, Phase: PhaseStable}
}

// MutatingEpoch 构造一个 mutating epoch 期望值。
func MutatingEpoch(value int64, operationID string) Epoch {
	copied := operationID
	return Epoch{SchemaVersion: EpochSchemaVersion, Epoch: value, Phase: PhaseMutating, OperationID: &copied}
}

// EncodeEpoch 输出 canonical epoch 文档。
func EncodeEpoch(epoch Epoch) ([]byte, error) {
	if err := epoch.Validate(); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(epoch)
	if err != nil {
		return nil, protocolRecoveryFailed("epoch-unencodable")
	}
	document := append(encoded, '\n')
	if len(document) > MaxEpochBytes {
		return nil, protocolRecoveryFailed("epoch-over-limit")
	}
	return document, nil
}

// DecodeEpoch 严格解析 epoch。
func DecodeEpoch(data []byte) (Epoch, error) {
	if len(data) > MaxEpochBytes {
		return Epoch{}, protocolRecoveryFailed("epoch-over-limit")
	}
	var parsed Epoch
	if err := storage.DecodeVersionedJSON(data, &parsed, EpochSchemaVersion); err != nil {
		return Epoch{}, protocolRecoveryFailed("epoch-schema")
	}
	if err := parsed.Validate(); err != nil {
		return Epoch{}, err
	}
	return parsed, nil
}

// JournalKind 是 attachment 事务的封闭种类。
type JournalKind string

const (
	// KindAttach 表示一次普通 attach。
	KindAttach JournalKind = "attach"
	// KindDetach 表示一次 detach。
	KindDetach JournalKind = "detach"
	// KindRebind 表示把 workspace 从 A 改绑到 B。
	KindRebind JournalKind = "rebind"
	// KindNewCommit 表示 `session new` 的初始 attachment 提交。
	KindNewCommit JournalKind = "new-commit"
	// KindCapacityGC 表示容量回收（删除 orphan binding）。
	KindCapacityGC JournalKind = "capacity-gc"
	// KindKillCommit 表示 kill 的 detach-all。
	//
	// kill 的不可逆线性化点是 killing state 的 revision CAS；本 kind 只表示“commit 之后
	// 的 detach-all 批次”，不承担 kill 授权。
	KindKillCommit JournalKind = "kill-commit"
)

// Valid 判断 kind 是否属于封闭枚举。
func (k JournalKind) Valid() bool {
	switch k {
	case KindAttach, KindDetach, KindRebind, KindNewCommit, KindCapacityGC, KindKillCommit:
		return true
	}
	return false
}

// JournalStateRef 是事务前观察到的 state 版本。
type JournalStateRef struct {
	// Revision 是写入方读到的 durable revision。
	Revision int `json:"revision"`
	// StateDigest 是该 revision 的 canonical 摘要。
	StateDigest string `json:"stateDigest"`
}

// JournalStateFinal 是事务的 exact final state。
//
// 保存完整 final state（而不是 attachments patch）让崩溃重放在不猜其他字段的前提下收敛；
// revision 必须恰为 expected + 1。
type JournalStateFinal struct {
	// Revision 是 final revision。
	Revision int `json:"revision"`
	// StateDigest 是 final state 的 canonical 摘要。
	StateDigest string `json:"stateDigest"`
	// State 是完整的 versioned session state 对象。
	State json.RawMessage `json:"state"`
}

// JournalSession 是一个受影响 Session 的期望/最终版本。
type JournalSession struct {
	// SessionID 是不可变 UUID。
	SessionID string `json:"sessionId"`
	// Expected 是事务开始前的版本。
	Expected JournalStateRef `json:"expected"`
	// Final 是事务必须收敛到的版本。
	Final JournalStateFinal `json:"final"`
}

// JournalBinding 是一条 forward binding 的期望/最终内容。
type JournalBinding struct {
	// BindingID 是绑定 UUID。
	BindingID string `json:"bindingId"`
	// WorkspacePath 是该绑定的 canonical 路径。
	WorkspacePath string `json:"workspacePath"`
	// WorkspaceHash 是该路径的摘要；它同时决定 binding 文件位置。
	WorkspaceHash string `json:"workspaceHash"`
	// ExpectedBindingDigest 是事务前的 digest；null 精确表示文件应 absent。
	ExpectedBindingDigest *string `json:"expectedBindingDigest"`
	// FinalBindingDigest 是事务后的 digest；null 精确表示文件应 absent。
	FinalBindingDigest *string `json:"finalBindingDigest"`
	// FinalBinding 是事务后的完整记录；与 FinalBindingDigest 必须同时为 null 或同时非 null。
	FinalBinding *Binding `json:"finalBinding"`
}

// Journal 是 attachment write-ahead journal 的精确内容。
//
// 它描述“最终目标”，不描述“上一步是否成功”：replay 对每个对象只接受 current == expected
// （写 final）或 current == final（no-op），第三种状态一律 recovery failure。
type Journal struct {
	// SchemaVersion 固定为 1。
	SchemaVersion int `json:"schemaVersion"`
	// OperationID 是本次事务的 operation；必须与 epoch 的 mutating operation 相同。
	OperationID string `json:"operationId"`
	// Kind 是事务种类。
	Kind JournalKind `json:"kind"`
	// CreatedAt 是事务发布时刻。
	CreatedAt string `json:"createdAt"`
	// Sessions 是受影响的 1..2 个 Session。
	Sessions []JournalSession `json:"sessions"`
	// Bindings 是受影响的 binding 变更（可为空）。
	Bindings []JournalBinding `json:"bindings"`
}

// EncodeJournal 输出 canonical journal 文档，并执行全部 schema/语义校验。
func EncodeJournal(journal Journal) ([]byte, error) {
	if err := ValidateJournal(journal); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(journal)
	if err != nil {
		return nil, protocolRecoveryFailed("journal-unencodable")
	}
	document := append(encoded, '\n')
	if len(document) > MaxJournalBytes {
		return nil, protocolRecoveryLimit()
	}
	return document, nil
}

// JournalBytes 返回 journal 的 canonical 字节；调用方用逐字节比较判断“读到的就是计划的那份”。
func JournalBytes(journal Journal) ([]byte, error) { return EncodeJournal(journal) }

// DecodeJournal 严格解析 journal。
//
// 它同时返回原始字节，供“发布失败后复读是否等于计划”的比较使用；解析成功即意味着 schema、
// cap 与 final state digest/图闭合都成立，调用方不需要再做第二遍语义校验。
func DecodeJournal(data []byte) (Journal, []byte, error) {
	if len(data) > MaxJournalBytes {
		return Journal{}, nil, protocolRecoveryFailed("journal-over-limit")
	}
	var parsed Journal
	if err := storage.DecodeVersionedJSON(data, &parsed, JournalSchemaVersion); err != nil {
		return Journal{}, nil, protocolRecoveryFailed("journal-schema")
	}
	if err := ValidateJournal(parsed); err != nil {
		return Journal{}, nil, err
	}
	canonical, err := EncodeJournal(parsed)
	if err != nil {
		return Journal{}, nil, err
	}
	if !bytes.Equal(canonical, data) {
		return Journal{}, nil, protocolRecoveryFailed("journal-not-canonical")
	}
	return parsed, canonical, nil
}

// DecodedStates 解析并返回每个 journal session 的 final state。
func (j Journal) DecodedStates() ([]session.State, error) {
	states := make([]session.State, 0, len(j.Sessions))
	for _, entry := range j.Sessions {
		state, err := session.DecodeState(entry.Final.State)
		if err != nil {
			return nil, protocolRecoveryFailed("journal-final-state")
		}
		states = append(states, state)
	}
	return states, nil
}

// ValidateJournal 校验 journal 的 schema、cap、digest 与 forward/reverse 图闭合。
//
// 图闭合是 replay 的前提：缺边、重复边、跨 session 边都不可 replay。这里在锁内只做纯计算，
// 不访问文件系统。
func ValidateJournal(j Journal) error {
	if j.SchemaVersion != JournalSchemaVersion {
		return protocolRecoveryFailed("journal-schema-version")
	}
	if !session.ValidSessionID(j.OperationID) {
		return protocolRecoveryFailed("journal-operation-id")
	}
	if !j.Kind.Valid() {
		return protocolRecoveryFailed("journal-kind")
	}
	if !session.ValidTimestamp(j.CreatedAt) {
		return protocolRecoveryFailed("journal-created-at")
	}
	if len(j.Sessions) < 1 || len(j.Sessions) > MaxJournalSessions {
		return protocolRecoveryLimit()
	}
	if len(j.Bindings) > MaxJournalBindings {
		return protocolRecoveryLimit()
	}
	seenSessions := map[string]struct{}{}
	for _, entry := range j.Sessions {
		if !session.ValidSessionID(entry.SessionID) {
			return protocolRecoveryFailed("journal-session-id")
		}
		if _, duplicate := seenSessions[entry.SessionID]; duplicate {
			return protocolRecoveryFailed("journal-session-duplicate")
		}
		seenSessions[entry.SessionID] = struct{}{}
		if entry.Expected.Revision < 1 || !storage.IsDigestHex(entry.Expected.StateDigest) {
			return protocolRecoveryFailed("journal-expected")
		}
		if entry.Final.Revision != entry.Expected.Revision+1 || !storage.IsDigestHex(entry.Final.StateDigest) {
			return protocolRecoveryFailed("journal-final")
		}
		if len(entry.Final.State) == 0 {
			return protocolRecoveryFailed("journal-final-state-missing")
		}
	}
	seenBindings := map[string]struct{}{}
	seenHashes := map[string]struct{}{}
	for _, binding := range j.Bindings {
		if !session.ValidSessionID(binding.BindingID) {
			return protocolRecoveryFailed("journal-binding-id")
		}
		if !storage.IsDigestHex(binding.WorkspaceHash) {
			return protocolRecoveryFailed("journal-workspace-hash")
		}
		if binding.ExpectedBindingDigest != nil && !storage.IsDigestHex(*binding.ExpectedBindingDigest) {
			return protocolRecoveryFailed("journal-expected-binding-digest")
		}
		if binding.FinalBindingDigest != nil && !storage.IsDigestHex(*binding.FinalBindingDigest) {
			return protocolRecoveryFailed("journal-final-binding-digest")
		}
		if (binding.FinalBinding == nil) != (binding.FinalBindingDigest == nil) {
			return protocolRecoveryFailed("journal-final-binding-shape")
		}
		if binding.FinalBinding != nil {
			expected := Canonical{Path: binding.WorkspacePath, Hash: binding.WorkspaceHash}
			if binding.FinalBinding.BindingID != binding.BindingID ||
				binding.FinalBinding.WorkspacePath != binding.WorkspacePath ||
				binding.FinalBinding.WorkspaceHash != binding.WorkspaceHash {
				return protocolRecoveryFailed("journal-final-binding-identity")
			}
			if err := ValidateBinding(*binding.FinalBinding); err != nil {
				return protocolRecoveryFailed("journal-final-binding")
			}
			if err := expected.Validate(); err != nil {
				return protocolRecoveryFailed("journal-final-binding-workspace")
			}
			digest, err := BindingDigest(binding.FinalBinding)
			if err != nil || digest == nil || *digest != *binding.FinalBindingDigest {
				return protocolRecoveryFailed("journal-final-binding-digest-mismatch")
			}
		}
		if _, duplicate := seenBindings[binding.BindingID]; duplicate {
			return protocolRecoveryFailed("journal-binding-duplicate")
		}
		seenBindings[binding.BindingID] = struct{}{}
		if _, duplicate := seenHashes[binding.WorkspaceHash]; duplicate {
			return protocolRecoveryFailed("journal-workspace-duplicate")
		}
		seenHashes[binding.WorkspaceHash] = struct{}{}
	}
	states, err := j.DecodedStates()
	if err != nil {
		return err
	}
	for index, entry := range j.Sessions {
		state := states[index]
		if state.Identity().ID != entry.SessionID {
			return protocolRecoveryFailed("journal-final-state-id")
		}
		if state.Identity().Revision != entry.Final.Revision {
			return protocolRecoveryFailed("journal-final-state-revision")
		}
		digest, digestErr := DigestOfState(state)
		if digestErr != nil || digest != entry.Final.StateDigest {
			return protocolRecoveryFailed("journal-final-state-digest")
		}
		if len(state.Identity().Attachments) > session.MaxRecoveryAttachments {
			return protocolRecoveryLimit()
		}
	}
	return validateExactFinalGraph(states, j.Bindings)
}

// validateExactFinalGraph 校验 forward binding 与 reverse index 一一对应。
func validateExactFinalGraph(states []session.State, bindings []JournalBinding) error {
	type reverseEntry struct {
		sessionID string
		session   *session.Meta
		entry     session.Attachment
	}
	reverses := make([]reverseEntry, 0, 8)
	for _, state := range states {
		meta := state.Identity()
		for _, entry := range meta.Attachments {
			reverses = append(reverses, reverseEntry{sessionID: meta.ID, session: meta, entry: entry})
		}
	}
	for _, binding := range bindings {
		related := make([]reverseEntry, 0, 2)
		for _, candidate := range reverses {
			if candidate.entry.BindingID == binding.BindingID ||
				candidate.entry.WorkspaceHash == binding.WorkspaceHash {
				related = append(related, candidate)
			}
		}
		if binding.FinalBinding == nil {
			if len(related) != 0 {
				return protocolRecoveryFailed("journal-graph-dangling-reverse")
			}
			continue
		}
		forward := binding.FinalBinding
		exact := 0
		for _, candidate := range related {
			if candidate.sessionID == forward.SessionID &&
				candidate.session.Name == forward.SessionName &&
				candidate.entry.BindingID == forward.BindingID &&
				candidate.entry.WorkspacePath == forward.WorkspacePath &&
				candidate.entry.WorkspaceHash == forward.WorkspaceHash &&
				candidate.entry.AttachedAt == forward.AttachedAt {
				exact++
			}
		}
		if len(related) != 1 || exact != 1 {
			return protocolRecoveryFailed("journal-graph-forward")
		}
	}
	for _, candidate := range reverses {
		matches := 0
		for _, binding := range bindings {
			if binding.FinalBinding == nil {
				continue
			}
			if binding.BindingID == candidate.entry.BindingID &&
				binding.WorkspacePath == candidate.entry.WorkspacePath &&
				binding.WorkspaceHash == candidate.entry.WorkspaceHash &&
				binding.FinalBinding.SessionID == candidate.sessionID &&
				binding.FinalBinding.SessionName == candidate.session.Name &&
				binding.FinalBinding.AttachedAt == candidate.entry.AttachedAt {
				matches++
			}
		}
		if matches != 1 {
			return protocolRecoveryFailed("journal-graph-reverse")
		}
	}
	return nil
}

// protocolRecoveryFailed 构造“epoch/journal 无法解释”的稳定错误。
func protocolRecoveryFailed(reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeRecoveryFailed,
		"Workspace attachment transaction could not be recovered", protocol.Object{"reason": reason})
}

// RecoveryFailedError 暴露给 attach 事务的同类错误构造。
func RecoveryFailedError(reason string) error { return protocolRecoveryFailed(reason) }

// RecoveryLimitError 暴露恢复硬上限错误。
func RecoveryLimitError() error { return protocolRecoveryLimit() }

// EpochExhaustedError 构造 epoch 无法继续推进的错误。
func EpochExhaustedError() error {
	return protocol.NewError(protocol.CategoryOperational, "SESSION_ATTACHMENT_EPOCH_EXHAUSTED",
		"Workspace attachment transaction epoch is exhausted", nil)
}

// AddEpoch 在检查 safe 上限后推进 epoch。
//
// 接近 Number.MAX_SAFE_INTEGER 时无法再表达奇偶推进，必须显式失败而不是溢出。
func AddEpoch(base int64, delta int64) (int64, error) {
	if base < 0 || delta < 0 || base > MaxSafeEpoch-delta {
		return 0, EpochExhaustedError()
	}
	return base + delta, nil
}
