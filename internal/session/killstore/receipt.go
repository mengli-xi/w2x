// Package killstore 实现 kill 回执（kill receipt）的有界持久化账本。
//
// 职责边界：
//   - 回执 schema 与严格编解码（字段顺序固定、未知字段/重复 key/规范形状不符都拒绝）；
//   - 容量与淘汰：单条 256 KiB、整体 10 MiB、30 天与同名 20 条，`prepared-capacity |
//     committed-killing | resources-deleted` 永不淘汰；
//   - `prepared-capacity` 的 live claim（谁在做这次永久删除、以哪份 state digest 授权）；
//   - `completed/nameMappingFinalized` 的收尾事实，供 `session new` 与重复 kill 判断。
//
// 不负责：destructive 删除本身、所有权证明、name 映射写入与命令输出。那些属于
// internal/session/kill 与 internal/commands/session。账本只保存 non-sensitive 事实：不含
// identity nonce、generated config 内容、请求正文或内部路径。
package killstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// SchemaVersion 是回执账本当前写出的 schema 版本。
//
// v2 在 dataVersion 2 内加入 `resources.config` 与 `abortedRounds` 两个必填字段（R22 就地修订）。
// reader 必须能读已经交付的旧版本：v1 是检查点 1（提交 1054aac）已交给用户验收的格式，真实 HOME
// 里有 v1 数据，读到 v1 时在内存里升级（upgradeV1Ledger），不就地改写文件；下一次因为别的原因
// 写账本时，自然按 v2 编码落盘。
const SchemaVersion = 2

// SchemaVersionV1 是检查点 1 交付的账本版本。
//
// 它的每条回执没有 `resources.config`（解出来是空串）与 `abortedRounds`（没有 Round）。缺失的
// `config` 不能当成 pending 之外的值继续校验，必须先升级；除此之外的字段集合与 v2 完全一致。
const SchemaVersionV1 = 1

// 容量上限。全部在构造 JSON 之前生效。
const (
	// MaxStoreBytes 是整个账本序列化后的字节上限（契约固定 10 MiB）。
	MaxStoreBytes = 10 * 1024 * 1024
	// MaxReceiptBytes 是单条 canonical 回执的字节上限（契约固定 256 KiB）。
	MaxReceiptBytes = 256 * 1024
	// MaxAttempts 是同一 UUID kill invocation 的 bounded attempt 摘要数量。
	MaxAttempts = 20
	// MaxWarningCodes 是每条回执保留的 warning code 数量上限。
	MaxWarningCodes = 20
	// MaxDetachedWorkspaces 是 detachedWorkspaces 的条数上限。
	MaxDetachedWorkspaces = 32
	// MaxAbortedRounds 是 abortedRounds 的条数上限。
	//
	// 首版同一 Session 同时最多一个 open Round，因此回执最多记录一个被 kill fence 掉的 round ID。
	MaxAbortedRounds = 1
	// MaxReceiptsPerName 是同一可复用 name 最多保留的真实 kill receipt 数量。
	MaxReceiptsPerName = 20
	// RetentionDays 是 completed receipt 的保留天数，只从 deletedAt 起算。
	RetentionDays = 30
)

// Retention 是 30 天的淘汰窗口。
const Retention = RetentionDays * 24 * time.Hour

// 稳定错误码。
const (
	// CodeCapacity 表示账本容量不足以容纳本次 kill 的最大可能增长。
	CodeCapacity = "SESSION_KILL_RECEIPT_CAPACITY"
	// CodeCorrupt 表示账本文件不可信（schema/形状/交叉事实不一致）。
	CodeCorrupt = "SESSION_KILL_RECEIPT_CORRUPT"
)

// Phase 是回执阶段。
//
// 只有 `prepared-capacity` 是“尚未提交”，可被取消/接管；其余三个阶段都属于已提交或已完成的
// destructive 事实，任何 cleanup 都不得淘汰它们。
type Phase string

const (
	// PhasePreparedCapacity 表示只预留了容量与 claim，尚未做任何 destructive mutation。
	PhasePreparedCapacity Phase = "prepared-capacity"
	// PhaseCommittedKilling 表示 killing 已提交（session state 或回执本身是 commit 点）。
	PhaseCommittedKilling Phase = "committed-killing"
	// PhaseResourcesDeleted 表示资源已删除，只剩 session state 与 name mapping 收尾。
	PhaseResourcesDeleted Phase = "resources-deleted"
	// PhaseCompleted 表示永久删除已完成。
	PhaseCompleted Phase = "completed"
)

// InProgress 判断回执是否仍处于未完成阶段。
func (p Phase) InProgress() bool { return p != PhaseCompleted }

// EligibleForEviction 判断该回执是否允许被淘汰。
//
// 未完成阶段（含 completed 但 name mapping 未收尾）永远不可淘汰：它们是旧 name mapping 与
// “state 缺失”事实的唯一解释，淘汰它们会让后续命令把进行中的删除误判成损坏或不存在。
func (p Phase) EligibleForEviction(nameMappingFinalized bool) bool {
	return p == PhaseCompleted && nameMappingFinalized
}

// Step 是一次 kill 的删除批次（固定枚举，按批推进）。
type Step string

const (
	// StepProcess 是“停止 owned 进程树”批次。
	StepProcess Step = "process"
	// StepStorage 是“删除 Whistle storage”批次。
	StepStorage Step = "storage"
	// StepRuntime 是“删除 generated config / Starting metadata / error file”批次。
	StepRuntime Step = "runtime"
	// StepOperations 是“删除本 Session 的 operations 记账”批次。
	StepOperations Step = "operations"
	// StepConfig 是“删除 Session 自己的 Rules/Values/Record 配置子树”批次。
	StepConfig Step = "config"
	// StepState 是“清理 attachments、删除 session state”批次。
	StepState Step = "state"
)

// Steps 是固定批次顺序；kill 只能从左到右推进。
var Steps = []Step{StepProcess, StepStorage, StepRuntime, StepOperations, StepConfig, StepState}

// Valid 判断 Step 是否属于封闭枚举。
func (s Step) Valid() bool {
	for _, known := range Steps {
		if s == known {
			return true
		}
	}
	return false
}

// ResourceStatus 是单个资源类别的单调结果。
type ResourceStatus string

const (
	// StatusPending 表示尚未处理。
	StatusPending ResourceStatus = "pending"
	// StatusDeleted 表示已确认删除。
	StatusDeleted ResourceStatus = "deleted"
	// StatusAbsent 表示已证明本来就不存在。
	StatusAbsent ResourceStatus = "absent"
	// StatusSkipped 表示按语义无需处理（例如没有 workspace binding）。
	StatusSkipped ResourceStatus = "skipped"
)

// Terminal 判断资源状态是否已是终态。
func (s ResourceStatus) Terminal() bool {
	return s == StatusDeleted || s == StatusAbsent || s == StatusSkipped
}

// ResourceEntry 是一个资源类别的名称与状态。
type ResourceEntry struct {
	// Name 是稳定的 JSON 字段名。
	Name string
	// Status 是该类别的结果。
	Status ResourceStatus
}

// Resources 是回执里各资源类别的结果。
//
// 类别与 internal/session.KillResources 完全一致：w2x 没有 Collector、Live Store、Round 流量或
// 账本，因此不保留 collector/captures/rounds 槽位（空壳槽位会让“已验证删除”变成一句没有对应
// 资源的声明）。
type Resources struct {
	// Process 是 Whistle 主进程。
	Process ResourceStatus `json:"process"`
	// Sidecars 是 owned sidecar 进程。
	Sidecars ResourceStatus `json:"sidecars"`
	// Storage 是 Whistle storage 目录。
	Storage ResourceStatus `json:"storage"`
	// Runtime 是 generated config、Starting metadata 与 error file。
	Runtime ResourceStatus `json:"runtime"`
	// Operations 是 operations 记账目录。
	Operations ResourceStatus `json:"operations"`
	// Config 是 sessions/<uuid> 下的 rules/values/records 配置子树。
	Config ResourceStatus `json:"config"`
	// State 是 sessions/<uuid> durable state。
	State ResourceStatus `json:"state"`
	// WorkspaceBindings 是 workspace attachment 绑定。
	WorkspaceBindings ResourceStatus `json:"workspaceBindings"`
}

// Entries 按固定顺序返回 (名称, 状态)，供校验、投影与批次推进共用一份定义。
func (r Resources) Entries() []ResourceEntry {
	return []ResourceEntry{
		{"process", r.Process},
		{"sidecars", r.Sidecars},
		{"storage", r.Storage},
		{"runtime", r.Runtime},
		{"operations", r.Operations},
		{"config", r.Config},
		{"state", r.State},
		{"workspaceBindings", r.WorkspaceBindings},
	}
}

// AllTerminal 判断所有资源是否都已到终态。
func (r Resources) AllTerminal() bool {
	for _, entry := range r.Entries() {
		if !entry.Status.Terminal() {
			return false
		}
	}
	return true
}

// Claim 是 `prepared-capacity` 阶段的 live claim。
//
// 它让“谁正在做这次永久删除”成为可判定事实：另一个进程只能证明 claimant 的 PID+birth 已 stale，
// 且不存在 matching killing state 时，才允许接管。`ExpectedStateDigest` 为 nil 表示目标尚未发布
// 过 state（name reservation-only 回执）。
type Claim struct {
	// ClaimToken 是本次 claim 的独立 UUID v4。
	ClaimToken string `json:"claimToken"`
	// PID 是 claimant 进程 PID。
	PID int `json:"pid"`
	// ProcessStartID 是 claimant 的 birth token。
	ProcessStartID string `json:"processStartId"`
	// ClaimedAt 是 claim 时间。
	ClaimedAt string `json:"claimedAt"`
	// ExpectedStateDigest 是 claim 时读到的 state 摘要；state 缺失时为 null。
	ExpectedStateDigest *string `json:"expectedStateDigest"`
}

// Attempt 是一条 bounded attempt 摘要。
//
// 它让 repeated kill 可排查，但不会被当成新的 deletion event：真正的删除只在回执阶段推进里表达。
type Attempt struct {
	// AttemptedAt 是本次尝试时间。
	AttemptedAt string `json:"attemptedAt"`
	// PreviousPhase 是本次尝试开始时回执所在阶段。
	PreviousPhase Phase `json:"previousPhase"`
	// OutcomeCode 是本次尝试的稳定结果码（成功用 SESSION_KILLED）。
	OutcomeCode string `json:"outcomeCode"`
	// CompletedStep 是本次尝试最后完成的批次；没有则为 null。
	CompletedStep *Step `json:"completedStep"`
	// PendingStep 是本次尝试仍未完成的批次；没有则为 null。
	PendingStep *Step `json:"pendingStep"`
}

// TargetKind 是回执对应的目标种类。
//
// 它只用于区分“目标从未发布过 state（name reservation-only）”与正常 Session：state 缺失时，
// 前者仍可收尾，后者按 corruption 处理。
type TargetKind string

const (
	// TargetAllocated 表示目标已经分配过 storage（running/stopped/stopping 等）。
	TargetAllocated TargetKind = "allocated"
	// TargetCandidate 表示目标仍是启动 candidate（creating/starting 等）。
	TargetCandidate TargetKind = "candidate"
	// TargetNameReservation 表示目标只有 name reservation、从未发布 state。
	TargetNameReservation TargetKind = "name-reservation"
	// TargetUnallocated 表示目标已发布 state，但还没有分配 storage/port（creating reserved）。
	TargetUnallocated TargetKind = "unallocated"
)

// Target 是回执的最小目标投影。
type Target struct {
	// Kind 是目标种类。
	Kind TargetKind `json:"kind"`
}

// Receipt 是一条 canonical kill 回执。
//
// 字段顺序即 JSON 输出顺序。它同时是 audit 记录与 crash recovery 的唯一证据：不为“方便”保存
// nonce、config 内容、请求正文或内部路径。
type Receipt struct {
	// SchemaVersion 是回执自身的版本；当前写出一律是 2（v1 账本在读取时升级）。
	SchemaVersion int `json:"schemaVersion"`
	// ReceiptID 是回执自身的 UUID v4。
	ReceiptID string `json:"receiptId"`
	// SessionID 是被删除的不可变 Session UUID。
	SessionID string `json:"sessionId"`
	// SessionName 是 kill 时的 session name（历史事实，不作为 name 别名回退）。
	SessionName string `json:"sessionName"`
	// OperationID 是当前授权的 kill operation ID。
	OperationID string `json:"operationId"`
	// Target 是目标种类。
	Target Target `json:"target"`
	// Phase 是回执阶段。
	Phase Phase `json:"phase"`
	// PreviousLifecycle 是 kill 前的 lifecycle；reservation-only 时为 null。
	PreviousLifecycle *string `json:"previousLifecycle"`
	// NameMappingFinalized 表示旧 name mapping 已确认删除/不再指向该 UUID。
	NameMappingFinalized bool `json:"nameMappingFinalized"`
	// Claim 是 prepared 阶段的 live claim；其余阶段保留历史 claim 便于排查。
	Claim *Claim `json:"claim"`
	// Resources 是各资源类别结果。
	Resources Resources `json:"resources"`
	// CompletedSteps 是按顺序完成的删除批次。
	CompletedSteps []Step `json:"completedSteps"`
	// PendingStep 是下一个要处理的批次；全部完成时为 null。
	PendingStep *Step `json:"pendingStep"`
	// WarningCodes 是本次 kill 产生的 warning code（不含消息正文）。
	WarningCodes []string `json:"warningCodes"`
	// AbortedRounds 是被 kill commit fence 成 aborting 的 Round ID。
	//
	// 它是“这次 kill 打断了一个正在录音的 Round”的唯一 durable 证据：即使后续清理失败，重复 kill
	// 也能据此恢复同一条 warning，而不用重新读已被删除的 Session state。
	AbortedRounds []string `json:"abortedRounds"`
	// DetachedWorkspaces 是被清理的 workspace 路径。
	DetachedWorkspaces []string `json:"detachedWorkspaces"`
	// Attempts 是最近 20 次同 UUID kill invocation 的摘要。
	Attempts []Attempt `json:"attempts"`
	// IdempotentRetryCount 是“已删除后再次 kill”的次数（饱和计数）。
	IdempotentRetryCount int `json:"idempotentRetryCount"`
	// CreatedAt 是回执创建时间。
	CreatedAt string `json:"createdAt"`
	// UpdatedAt 是最近一次回执写入时间。
	UpdatedAt string `json:"updatedAt"`
	// DeletedAt 是 completed 时间；未完成时为 null。
	DeletedAt *string `json:"deletedAt"`
	// LastRetriedAt 是最近一次幂等 retry 时间。
	LastRetriedAt *string `json:"lastRetriedAt"`
}

// document 是账本文件形状。
type document struct {
	// SchemaVersion 是账本文件的版本：落盘一律是 2；读到 1 时升级成 2 再校验。
	SchemaVersion int `json:"schemaVersion"`
	// Receipts 按创建顺序保存回执。
	Receipts []Receipt `json:"receipts"`
}

// emptyDocument 返回空账本。
func emptyDocument() document { return document{SchemaVersion: SchemaVersion, Receipts: []Receipt{}} }

// encodeDocument 输出 canonical 账本字节并校验总容量。
//
// 容量检查放在编码之后：只有真正要落盘的字节数才是 10 MiB 上限的依据，不用估算值替代。
// limit 是本次账本允许的最大字节数（生产固定 MaxStoreBytes，测试可注入更小的值覆盖容量路径）。
func encodeDocument(doc document, limit int) ([]byte, error) {
	if doc.Receipts == nil {
		doc.Receipts = []Receipt{}
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, capacityError("STORE_TOO_LARGE", limit)
	}
	return data, nil
}

// decodeDocument 严格解析账本。
//
// 顺序固定：字节上限 → 文档级严格 JSON（重复 key/尾随内容）→ 按文件版本分发 → 每条回执语义校验 →
// 重新编码逐字节比较。最后的比较能拒绝“必需字段缺失/数组写成 null”这类只有规范形状才能发现的
// 损坏，而不是把它们当成默认值继续写回。版本分发先读 schemaVersion 再选对应 wire 类型：v1 与 v2
// 的字段集合不同，用同一个宽对象解码会让“旧回执带了新字段”这类损坏被静默吞掉。
func decodeDocument(data []byte, limit int) (document, error) {
	if len(data) == 0 {
		return document{}, corruptError("EMPTY_DOCUMENT", nil)
	}
	if len(data) > limit {
		return document{}, corruptError("STORE_TOO_LARGE", nil)
	}
	// probe 只取 schemaVersion 选 wire 类型，故意不用严格解码：严格解码会把 receipts 当成未知字段。
	// 重复 key、未知字段、尾随内容由紧接着按版本做的严格解码与逐字节比较拒绝。
	var probe struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return document{}, corruptError("STORE_JSON_INVALID", err)
	}
	switch probe.SchemaVersion {
	case SchemaVersion:
		return decodeV2Document(data, limit)
	case SchemaVersionV1:
		// v1 是检查点 1 已交付的格式：在内存里升级，不就地改写文件。
		return decodeV1Document(data, limit)
	default:
		return document{}, corruptError("STORE_SCHEMA_VERSION", nil)
	}
}

// decodeV2Document 用 v2 wire 类型解析当前账本。
func decodeV2Document(data []byte, limit int) (document, error) {
	var doc document
	if err := storage.DecodeStrictJSON(data, &doc); err != nil {
		return document{}, corruptError("STORE_JSON_INVALID", err)
	}
	if doc.SchemaVersion != SchemaVersion {
		return document{}, corruptError("STORE_SCHEMA_VERSION", nil)
	}
	if err := validateDocument(doc); err != nil {
		return document{}, err
	}
	canonical, err := encodeDocument(doc, limit)
	if err != nil {
		return document{}, err
	}
	if !bytes.Equal(canonical, data) {
		return document{}, corruptError("STORE_SHAPE_MISMATCH", nil)
	}
	return doc, nil
}

// decodeV1Document 用 v1 的精确 wire 类型解析检查点 1 交付的账本，并升级成 v2 内存表示。
//
// 与 v2 相同的顺序：字节上限 → 严格 JSON（此时 `config`/`abortedRounds` 是未知字段，直接拒绝）→
// 每条回执语义校验（升级后逐条校验，严格程度不降低）→ 按 v1 形状重新编码逐字节比较。
func decodeV1Document(data []byte, limit int) (document, error) {
	var raw v1Document
	if err := storage.DecodeStrictJSON(data, &raw); err != nil {
		return document{}, corruptError("STORE_JSON_INVALID", err)
	}
	if raw.SchemaVersion != SchemaVersionV1 {
		return document{}, corruptError("STORE_SCHEMA_VERSION", nil)
	}
	doc, err := upgradeV1Document(raw)
	if err != nil {
		return document{}, err
	}
	if err := validateDocument(doc); err != nil {
		return document{}, err
	}
	canonical, err := encodeV1Document(raw)
	if err != nil {
		return document{}, err
	}
	if !bytes.Equal(canonical, data) {
		return document{}, corruptError("STORE_SHAPE_MISMATCH", nil)
	}
	return doc, nil
}

// validateDocument 校验账本内的全部回执与跨回执事实。
func validateDocument(doc document) error {
	if doc.Receipts == nil {
		return corruptError("STORE_RECEIPTS_NULL", nil)
	}
	seen := make(map[string]struct{}, len(doc.Receipts))
	for index := range doc.Receipts {
		receipt := doc.Receipts[index]
		if err := validateReceipt(receipt); err != nil {
			return err
		}
		if _, duplicate := seen[receipt.SessionID]; duplicate {
			// 同一 UUID 只允许一条回执：两条会让“已删除”与“进行中”同时成立。
			return corruptError("DUPLICATE_SESSION_RECEIPT", nil)
		}
		seen[receipt.SessionID] = struct{}{}
	}
	return nil
}

// validateReceipt 校验单条回执的语法、阶段一致性与容量事实。
func validateReceipt(r Receipt) error {
	if r.SchemaVersion != SchemaVersion {
		return corruptError("RECEIPT_SCHEMA_VERSION", nil)
	}
	for field, value := range map[string]string{
		"receiptId": r.ReceiptID, "sessionId": r.SessionID, "operationId": r.OperationID,
	} {
		if !session.ValidSessionID(value) {
			return corruptError("RECEIPT_"+field+"_INVALID", nil)
		}
	}
	if !session.ValidSessionName(r.SessionName) {
		return corruptError("RECEIPT_SESSION_NAME_INVALID", nil)
	}
	if !session.ValidTimestamp(r.CreatedAt) || !session.ValidTimestamp(r.UpdatedAt) {
		return corruptError("RECEIPT_TIMESTAMP_INVALID", nil)
	}
	switch r.Target.Kind {
	case TargetAllocated, TargetCandidate, TargetNameReservation, TargetUnallocated:
	default:
		return corruptError("RECEIPT_TARGET_KIND_INVALID", nil)
	}
	switch r.Phase {
	case PhasePreparedCapacity, PhaseCommittedKilling, PhaseResourcesDeleted, PhaseCompleted:
	default:
		return corruptError("RECEIPT_PHASE_INVALID", nil)
	}
	if r.PreviousLifecycle != nil {
		switch session.Status(*r.PreviousLifecycle) {
		case session.StatusCreating, session.StatusStarting, session.StatusRunning,
			session.StatusStopping, session.StatusStopped, session.StatusNeedsRecovery:
		default:
			return corruptError("RECEIPT_PREVIOUS_LIFECYCLE_INVALID", nil)
		}
	}
	if r.Phase == PhasePreparedCapacity {
		if r.Claim == nil {
			return corruptError("RECEIPT_CLAIM_REQUIRED", nil)
		}
		if r.DeletedAt != nil || r.NameMappingFinalized {
			return corruptError("RECEIPT_PREPARED_TERMINAL_FACT", nil)
		}
	}
	if r.Phase != PhaseCompleted && r.DeletedAt != nil {
		return corruptError("RECEIPT_DELETED_AT_BEFORE_COMPLETED", nil)
	}
	if r.Phase == PhaseCompleted {
		if r.DeletedAt == nil || !session.ValidTimestamp(*r.DeletedAt) {
			return corruptError("RECEIPT_DELETED_AT_INVALID", nil)
		}
	}
	if r.Claim != nil {
		if !session.ValidSessionID(r.Claim.ClaimToken) {
			return corruptError("RECEIPT_CLAIM_TOKEN_INVALID", nil)
		}
		if r.Claim.PID <= 0 {
			return corruptError("RECEIPT_CLAIM_PID_INVALID", nil)
		}
		if !session.ValidProcessStartID(r.Claim.ProcessStartID) {
			return corruptError("RECEIPT_CLAIM_PROCESS_START_ID_INVALID", nil)
		}
		if !session.ValidTimestamp(r.Claim.ClaimedAt) {
			return corruptError("RECEIPT_CLAIM_TIME_INVALID", nil)
		}
		if r.Claim.ExpectedStateDigest != nil && !session.ValidDigest(*r.Claim.ExpectedStateDigest) {
			return corruptError("RECEIPT_CLAIM_DIGEST_INVALID", nil)
		}
	}
	for _, entry := range r.Resources.Entries() {
		if entry.Status != StatusPending && !entry.Status.Terminal() {
			return corruptError("RECEIPT_RESOURCE_STATUS_INVALID", nil)
		}
	}
	if len(r.CompletedSteps) > len(Steps) {
		return corruptError("RECEIPT_COMPLETED_STEPS_TOO_LONG", nil)
	}
	for index, step := range r.CompletedSteps {
		if !step.Valid() {
			return corruptError("RECEIPT_COMPLETED_STEP_INVALID", nil)
		}
		if index > 0 && stepOrder(step) <= stepOrder(r.CompletedSteps[index-1]) {
			// checkpoint 只能按固定批次顺序追加；乱序说明写者绕过了批次机。
			return corruptError("RECEIPT_COMPLETED_STEPS_NOT_ORDERED", nil)
		}
	}
	if r.PendingStep != nil && !r.PendingStep.Valid() {
		return corruptError("RECEIPT_PENDING_STEP_INVALID", nil)
	}
	if len(r.WarningCodes) > MaxWarningCodes {
		return corruptError("RECEIPT_WARNING_CODES_TOO_LONG", nil)
	}
	for _, code := range r.WarningCodes {
		if !session.ValidSafeID(code) {
			return corruptError("RECEIPT_WARNING_CODE_INVALID", nil)
		}
	}
	if len(r.AbortedRounds) > MaxAbortedRounds {
		return corruptError("RECEIPT_ABORTED_ROUNDS_TOO_LONG", nil)
	}
	for _, roundID := range r.AbortedRounds {
		if !session.ValidSessionID(roundID) {
			return corruptError("RECEIPT_ABORTED_ROUND_ID_INVALID", nil)
		}
	}
	if len(r.DetachedWorkspaces) > MaxDetachedWorkspaces {
		return corruptError("RECEIPT_DETACHED_WORKSPACES_TOO_LONG", nil)
	}
	for _, path := range r.DetachedWorkspaces {
		if !session.ValidAbsolutePath(path) || len(path) > session.MaxPathBytes {
			return corruptError("RECEIPT_DETACHED_WORKSPACE_PATH_INVALID", nil)
		}
	}
	if len(r.Attempts) > MaxAttempts {
		return corruptError("RECEIPT_ATTEMPTS_TOO_LONG", nil)
	}
	for _, attempt := range r.Attempts {
		if !session.ValidTimestamp(attempt.AttemptedAt) {
			return corruptError("RECEIPT_ATTEMPT_TIME_INVALID", nil)
		}
		switch attempt.PreviousPhase {
		case PhasePreparedCapacity, PhaseCommittedKilling, PhaseResourcesDeleted, PhaseCompleted:
		default:
			return corruptError("RECEIPT_ATTEMPT_PHASE_INVALID", nil)
		}
		if !session.ValidSafeID(attempt.OutcomeCode) {
			return corruptError("RECEIPT_ATTEMPT_OUTCOME_INVALID", nil)
		}
		for _, step := range []*Step{attempt.CompletedStep, attempt.PendingStep} {
			if step != nil && !step.Valid() {
				return corruptError("RECEIPT_ATTEMPT_STEP_INVALID", nil)
			}
		}
	}
	if r.IdempotentRetryCount < 0 {
		return corruptError("RECEIPT_RETRY_COUNT_INVALID", nil)
	}
	if r.LastRetriedAt != nil && !session.ValidTimestamp(*r.LastRetriedAt) {
		return corruptError("RECEIPT_LAST_RETRIED_AT_INVALID", nil)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return corruptError("RECEIPT_MARSHAL_FAILED", err)
	}
	if len(data) > MaxReceiptBytes {
		return corruptError("RECEIPT_TOO_LARGE", nil)
	}
	return nil
}

// stepOrder 返回批次的固定序号。
func stepOrder(step Step) int {
	for index, known := range Steps {
		if step == known {
			return index
		}
	}
	return -1
}

// NextStep 返回 completedSteps 之后的下一个批次。
func NextStep(completed []Step) *Step {
	for _, step := range Steps {
		finished := false
		for _, done := range completed {
			if done == step {
				finished = true
				break
			}
		}
		if !finished {
			next := step
			return &next
		}
	}
	return nil
}

// capacityError 构造容量不足错误。
//
// 它必须发生在任何 destructive mutation 之前：容量不足不允许“先做一点再说”。
func capacityError(reason string, limit int) *protocol.Error {
	message := "The kill receipt store cannot reserve capacity for this kill"
	details := protocol.Object{
		"reasonCode": reason, "maxStoreBytes": limit, "maxReceiptBytes": MaxReceiptBytes,
	}
	e := protocol.NewError(protocol.CategoryOperational, CodeCapacity, message, details)
	return e.WithHints(protocol.Hint{
		Code:    "SESSION_KILL_RECEIPT_RETRY",
		Kind:    protocol.HintDiagnostic,
		Message: "Nothing was deleted. Retry once completed kill receipts expire or are pruned.",
	})
}

// corruptError 构造“账本不可信”错误。
//
// details 只给稳定 reason，不回显文件内容或路径：账本损坏不能被解释成“目标不存在”，也不能把
// 内部路径带进输出。
func corruptError(reason string, cause error) *protocol.Error {
	message := "The kill receipt store is not trustworthy"
	details := protocol.Object{"reasonCode": reason}
	var e *protocol.Error
	if cause != nil {
		e = protocol.Wrap(cause, protocol.CategoryOperational, CodeCorrupt, message, details)
	} else {
		e = protocol.NewError(protocol.CategoryOperational, CodeCorrupt, message, details)
	}
	return e.WithHints(protocol.Hint{
		Code:    "SESSION_KILL_RECEIPT_INSPECT",
		Kind:    protocol.HintDiagnostic,
		Message: "No session data was modified. Inspect the kill receipt ledger under the w2x go-v1 receipts directory.",
	})
}

// wrapStoreError 把任意错误折算成回执存储的稳定错误。
func wrapStoreError(err error) error {
	if err == nil {
		return nil
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe
	}
	return protocol.Wrap(err, protocol.CategoryOperational, session.CodeStateIOFailed,
		"Kill receipt store could not be read or written",
		protocol.Object{"operation": "kill-receipt-store", "reasonCode": storage.ReasonOf(err)})
}

// formatStamp 把时间格式化为 canonical UTC 毫秒串。
func formatStamp(value time.Time) string { return session.FormatTimestamp(value) }

// encodeReceipt 输出单条回执的 canonical 字节。
//
// 单条上限（256 KiB）在 validateReceipt 里已经检查；这里只负责编码，让容量预留能用真实字节数
// 而不是估算值计算剩余空间。
func encodeReceipt(receipt Receipt) ([]byte, error) { return json.Marshal(receipt) }
