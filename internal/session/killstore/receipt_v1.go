package killstore

import "encoding/json"

// v1 账本的精确 wire 形状。
//
// 检查点 1（提交 1054aac）交付的账本是 schemaVersion 1：每条回执没有 `resources.config` 与
// `abortedRounds` 两个槽位。用独立的 wire 类型而不是放宽 v2 的校验，才能同时做到：
//   - v1 回执带 `config` 或 `abortedRounds` 仍是未知字段，按 STORE_JSON_INVALID 拒绝；
//   - 重新编码逐字节比较仍按 v1 形状进行，缺失字段/数组写成 null 依旧无法通过。
//
// 嵌套的 claim/attempt/target 在两个版本间完全一致，直接复用 v2 类型。

// v1Document 是 schemaVersion 1 的账本文件形状。
type v1Document struct {
	// SchemaVersion 是文件版本；本类型只接受 1。
	SchemaVersion int `json:"schemaVersion"`
	// Receipts 按创建顺序保存回执。
	Receipts []v1Receipt `json:"receipts"`
}

// v1Receipt 是 schemaVersion 1 的单条回执；字段顺序即 JSON 输出顺序。
type v1Receipt struct {
	SchemaVersion        int         `json:"schemaVersion"`
	ReceiptID            string      `json:"receiptId"`
	SessionID            string      `json:"sessionId"`
	SessionName          string      `json:"sessionName"`
	OperationID          string      `json:"operationId"`
	Target               Target      `json:"target"`
	Phase                Phase       `json:"phase"`
	PreviousLifecycle    *string     `json:"previousLifecycle"`
	NameMappingFinalized bool        `json:"nameMappingFinalized"`
	Claim                *Claim      `json:"claim"`
	Resources            v1Resources `json:"resources"`
	CompletedSteps       []Step      `json:"completedSteps"`
	PendingStep          *Step       `json:"pendingStep"`
	WarningCodes         []string    `json:"warningCodes"`
	DetachedWorkspaces   []string    `json:"detachedWorkspaces"`
	Attempts             []Attempt   `json:"attempts"`
	IdempotentRetryCount int         `json:"idempotentRetryCount"`
	CreatedAt            string      `json:"createdAt"`
	UpdatedAt            string      `json:"updatedAt"`
	DeletedAt            *string     `json:"deletedAt"`
	LastRetriedAt        *string     `json:"lastRetriedAt"`
}

// v1Resources 是 schemaVersion 1 的资源类别结果；没有 config 槽位。
type v1Resources struct {
	Process           ResourceStatus `json:"process"`
	Sidecars          ResourceStatus `json:"sidecars"`
	Storage           ResourceStatus `json:"storage"`
	Runtime           ResourceStatus `json:"runtime"`
	Operations        ResourceStatus `json:"operations"`
	State             ResourceStatus `json:"state"`
	WorkspaceBindings ResourceStatus `json:"workspaceBindings"`
}

// toReceipt 把 v1 wire 值升级成 v2 内存表示。
//
// 升级规则（检查点 1 的事实，不是猜测）：
//   - abortedRounds 恒为空数组：检查点 1 没有 Round；
//   - resources.config：检查点 1 的 Session 没有 Rules/Values/Record 配置子树。phase=completed
//     说明 kill 已收敛完成，config 只可能是 absent；未完成的 v1 回执按 pending 处理，
//     completedSteps 里没有 config，下一次 kill 会走 config 批次——配置子树不存在时该批次的
//     结论是 absent，不报错也不跳过 state 批次，因此重试能收敛。
func (raw v1Receipt) toReceipt() Receipt {
	receipt := Receipt{
		SchemaVersion:        SchemaVersion,
		ReceiptID:            raw.ReceiptID,
		SessionID:            raw.SessionID,
		SessionName:          raw.SessionName,
		OperationID:          raw.OperationID,
		Target:               raw.Target,
		Phase:                raw.Phase,
		PreviousLifecycle:    raw.PreviousLifecycle,
		NameMappingFinalized: raw.NameMappingFinalized,
		Claim:                raw.Claim,
		Resources: Resources{
			Process:           raw.Resources.Process,
			Sidecars:          raw.Resources.Sidecars,
			Storage:           raw.Resources.Storage,
			Runtime:           raw.Resources.Runtime,
			Operations:        raw.Resources.Operations,
			Config:            StatusPending,
			State:             raw.Resources.State,
			WorkspaceBindings: raw.Resources.WorkspaceBindings,
		},
		CompletedSteps:       raw.CompletedSteps,
		PendingStep:          raw.PendingStep,
		WarningCodes:         raw.WarningCodes,
		AbortedRounds:        []string{},
		DetachedWorkspaces:   raw.DetachedWorkspaces,
		Attempts:             raw.Attempts,
		IdempotentRetryCount: raw.IdempotentRetryCount,
		CreatedAt:            raw.CreatedAt,
		UpdatedAt:            raw.UpdatedAt,
		DeletedAt:            raw.DeletedAt,
		LastRetriedAt:        raw.LastRetriedAt,
	}
	if receipt.Phase == PhaseCompleted {
		receipt.Resources.Config = StatusAbsent
	}
	return receipt
}

// upgradeV1Document 把整个 v1 账本升级成 v2 内存表示。
//
// 文档版本与回执版本必须一致：v1 文件里的每条回执都必须标 1。混写说明写者不是任何已交付的二进制，
// 按损坏拒绝，不去猜哪一层的版本号可信。
func upgradeV1Document(raw v1Document) (document, error) {
	doc := document{SchemaVersion: SchemaVersion, Receipts: make([]Receipt, 0, len(raw.Receipts))}
	for _, item := range raw.Receipts {
		if item.SchemaVersion != SchemaVersionV1 {
			return document{}, corruptError("RECEIPT_SCHEMA_VERSION", nil)
		}
		doc.Receipts = append(doc.Receipts, item.toReceipt())
	}
	return doc, nil
}

// encodeV1Document 输出 v1 账本的 canonical 字节，用于与磁盘字节逐字节比较。
//
// v1 文件由 json.Marshal(document) 直接落盘（无结尾 LF），因此这里保持同一种编码。
func encodeV1Document(raw v1Document) ([]byte, error) {
	if raw.Receipts == nil {
		raw.Receipts = []v1Receipt{}
	}
	return json.Marshal(raw)
}
