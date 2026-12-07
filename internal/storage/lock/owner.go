package lock

import (
	"encoding/json"
	"errors"
	"time"

	"w2x/internal/process"
	"w2x/internal/storage"
)

// ownerSchemaVersion 是 owner wire schema 的固定版本。
const ownerSchemaVersion = 1

const (
	// maxOwnerBytes 是 canonical owner JSON 的字节上限（契约固定 4 KiB）。
	maxOwnerBytes = 4096
	// maxArtifactEntries 是单个 resource 的 pending/quarantine 条目上限。
	//
	// 正常情况最多只有一两个中间态存在；上限让 artifact 扫描保持有界，超过即视为异常状态，
	// 不再继续枚举或回收。
	maxArtifactEntries = 16
	// incompleteOwnerGrace 处理 owner 缺失、损坏或尚未写完的锁目录。
	//
	// 这些目录不能立即回收：另一个进程可能刚刚 mkdir 成功、还没写入 owner。只能等宽限期过去。
	incompleteOwnerGrace = 10 * time.Second
	// ownerTimestampLayout 是 acquiredAt 的 canonical 格式（UTC、毫秒、Z 结尾）。
	ownerTimestampLayout = "2006-01-02T15:04:05.000Z"
)

// Operation 是 owner wire schema 里封闭的 mutation 标签集合。
//
// 标签只表示“哪类 mutation 持有锁”，不承载 leaf/mode 细节；恢复逻辑不得依赖它做状态判断。
type Operation string

const (
	// OperationSessionNew 表示新建 session。
	OperationSessionNew Operation = "session.new"
	// OperationSessionStart 表示启动已有 session。
	OperationSessionStart Operation = "session.start"
	// OperationSessionStop 表示停止 session。
	OperationSessionStop Operation = "session.stop"
	// OperationSessionKill 表示强制结束 session。
	OperationSessionKill Operation = "session.kill"
	// OperationSessionAttach 表示挂载 workspace/attachment。
	OperationSessionAttach Operation = "session.attach"
	// OperationSessionDetach 表示解除 attachment。
	OperationSessionDetach Operation = "session.detach"
	// OperationRecordMutate 覆盖 record create/remove/start/stop/abort。
	OperationRecordMutate Operation = "record.mutate"
	// OperationRulesMutate 覆盖 rules add/update/remove/apply/clear/reset。
	OperationRulesMutate Operation = "rules.mutate"
	// OperationRulesRebuild 表示显式 rules rebuild。
	OperationRulesRebuild Operation = "rules.rebuild"
	// OperationAttachmentReconcile 表示 attachment WAL 收敛。
	OperationAttachmentReconcile Operation = "attachment.reconcile"
	// OperationSessionNameReconcile 表示 session name 索引收敛。
	OperationSessionNameReconcile Operation = "session.name-reconcile"
	// OperationKillAudit 表示 kill 回执记账。
	OperationKillAudit Operation = "kill.audit"
	// OperationProfileMutate 覆盖 profile 文件的创建、编辑、保存、删除与 Session scope 导出。
	OperationProfileMutate Operation = "profile.mutate"
	// OperationFeedbackSubmit 表示 personal feedback 的预算检查与写入。
	//
	// 它是 feedback-budget 锁唯一的 mutation 标签：feedback 与 Session 数据无关，不能复用任何
	// session/record 标签，否则诊断日志会把本地反馈误记成 Session 状态变更。
	OperationFeedbackSubmit Operation = "feedback.submit"
)

// Valid 判断 operation 是否属于封闭集合。
func (o Operation) Valid() bool {
	switch o {
	case OperationSessionNew, OperationSessionStart, OperationSessionStop, OperationSessionKill,
		OperationSessionAttach, OperationSessionDetach, OperationRecordMutate, OperationRulesMutate,
		OperationRulesRebuild, OperationAttachmentReconcile, OperationSessionNameReconcile, OperationKillAudit,
		OperationFeedbackSubmit, OperationProfileMutate:
		return true
	}
	return false
}

// owner 是 owner.json 的精确 wire schema；字段顺序固定，不允许增删字段。
//
// 结构体字段就是允许的字段集合：解析时配合 storage.DecodeVersionedJSON 拒绝未知字段、重复 key、
// 尾随内容和未知 schemaVersion。
type owner struct {
	// SchemaVersion 是 owner schema 版本。
	SchemaVersion int `json:"schemaVersion"`
	// OwnerToken 是本次获取的随机 token，释放前用它证明目录仍属于自己。
	OwnerToken string `json:"ownerToken"`
	// PID 是持有者进程号；单独不构成身份证明。
	PID int `json:"pid"`
	// ProcessStartID 是持有者进程的版本化 birth token。
	ProcessStartID string `json:"processStartId"`
	// OperationID 是本次 mutation 的操作 ID。
	OperationID string `json:"operationId"`
	// Operation 是封闭的 mutation 标签。
	Operation Operation `json:"operation"`
	// Resource 是锁资源；必须与 canonical 锁路径互相反推。
	Resource storage.LockResource `json:"resource"`
	// AcquiredAt 是获取时刻的 canonical UTC 时间，只用于诊断，不参与 stale 判定。
	AcquiredAt string `json:"acquiredAt"`
}

// marshal 输出 canonical owner JSON，字段顺序由结构体决定，末尾补一个换行。
//
// 契约上限是 4 KiB；所有字段都已在 valid() 里收敛到定长语法，这里再显式守卫一次，避免将来放宽
// 字段后无意写出超限 owner。
func (o *owner) marshal() ([]byte, error) {
	data, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	document := append(data, '\n')
	if len(document) > maxOwnerBytes {
		return nil, errors.New("lock: owner document exceeds 4 KiB")
	}
	return document, nil
}

// parseOwner 严格解析 owner.json；任何不符合精确 schema 的文档都返回 false。
//
// 返回 false 的 owner 会被上层当作“无效 owner”，只允许按目录 mtime 宽限回收，不能按进程身份回收。
func parseOwner(data []byte) (*owner, bool) {
	var parsed owner
	if err := storage.DecodeVersionedJSON(data, &parsed, ownerSchemaVersion); err != nil {
		return nil, false
	}
	if !parsed.valid() {
		return nil, false
	}
	return &parsed, true
}

// valid 校验 wire schema 的每个封闭字段。
func (o *owner) valid() bool {
	if o.SchemaVersion != ownerSchemaVersion ||
		!storage.IsUUIDv4(o.OwnerToken) ||
		o.PID <= 0 ||
		!process.ValidTokenSyntax(o.ProcessStartID) ||
		!storage.IsUUIDv4(o.OperationID) ||
		!o.Operation.Valid() ||
		o.Resource.Validate() != nil ||
		!isCanonicalTimestamp(o.AcquiredAt) {
		return false
	}
	return true
}

// equal 判断两份 owner 是否逐字段相同，用于回读 own pending proof。
func (o *owner) equal(other *owner) bool {
	if o == nil || other == nil {
		return o == other
	}
	return o.SchemaVersion == other.SchemaVersion &&
		o.OwnerToken == other.OwnerToken &&
		o.PID == other.PID &&
		o.ProcessStartID == other.ProcessStartID &&
		o.OperationID == other.OperationID &&
		o.Operation == other.Operation &&
		o.Resource.Equal(other.Resource) &&
		o.AcquiredAt == other.AcquiredAt
}

// isCanonicalTimestamp 要求 acquiredAt 正好是 UTC 毫秒精度的 ISO 字符串。
//
// 允许任意 ISO 变体会让同一时刻出现多种写法，也让“所有者写的时间”失去可比性。
func isCanonicalTimestamp(value string) bool {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return false
	}
	return parsed.UTC().Format(ownerTimestampLayout) == value
}
