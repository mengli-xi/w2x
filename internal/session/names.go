package session

import (
	"bytes"
	"encoding/json"

	"w2x/internal/storage"
)

// NameRecord 是 `names/<name>.json` 的精确内容：name → UUID 的唯一 durable 入口。
//
// 它不承担历史查找或扫描职责：没有映射就返回不存在，绝不按 name 猜 UUID。读取方必须与本记录指向的
// state 交叉校验 `sessionId/name/operationId`，不一致按索引损坏处理。
//
// “retry 输入是否同一份”的 digest/plan 判断使用 `session new` 自己的 operation 证据
// （state 的 operation 字段），这里只保留 name→UUID 与创建 operation 的
// 交叉校验字段，避免在状态层固化 attachment 事务细节。
type NameRecord struct {
	// SchemaVersion 固定为 NameIndexSchemaVersion（name 记录结构自检查点 1 起没有变化）。
	SchemaVersion int `json:"schemaVersion"`
	// Name 是满足公开语法的 session name。
	Name string `json:"name"`
	// SessionID 是该 name 当前指向的不可变 UUID。
	SessionID string `json:"sessionId"`
	// CreationOperationID 必须等于 state 的 creationOperationId。
	CreationOperationID string `json:"operationId"`
	// Phase 是 reservation 进度。
	Phase NamePhase `json:"phase"`
	// CreatedAt 是 reservation 时间，创建后不变。
	CreatedAt string `json:"createdAt"`
	// UpdatedAt 是最近一次写入时间。
	UpdatedAt string `json:"updatedAt"`
}

// NewNameRecord 构造 reserved 阶段的 name 记录。
//
// reserved 允许初始 state 尚未发布（创建崩溃窗口）；此时 name 已不可被另一个 Session 占用。
func NewNameRecord(name, sessionID, creationOperationID string, clock Clock) NameRecord {
	stamp := FormatTimestamp(clock.Now())
	return NameRecord{
		SchemaVersion:       NameIndexSchemaVersion,
		Name:                name,
		SessionID:           sessionID,
		CreationOperationID: creationOperationID,
		Phase:               NamePhaseReserved,
		CreatedAt:           stamp,
		UpdatedAt:           stamp,
	}
}

// Activated 返回把记录推进到 active 的副本。
//
// 它只改 phase 与 updatedAt；sessionId/operationId/createdAt 不可变，激活时由 repository 反向校验
// 目标 state 确实存在且指向同一 Session。
func (r NameRecord) Activated(clock Clock) NameRecord {
	r.Phase = NamePhaseActive
	r.UpdatedAt = FormatTimestamp(clock.Now())
	return r
}

// EncodeNameRecord 输出 canonical name 记录文档。
func EncodeNameRecord(record NameRecord) ([]byte, error) {
	if err := validateNameRecord(record); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return nil, stateSchemaError("$", "unencodable-name-record")
	}
	document := append(encoded, '\n')
	if len(document) > MaxNameRecordBytes {
		return nil, stateSchemaError("$", "name-record-over-limit")
	}
	return document, nil
}

// DecodeNameRecord 严格解析 name 记录。
//
// 它与会话 state 使用同一套严格文档校验（重复 key、尾随内容、未知字段、必需字段齐全）；失败统一折算成
// `SESSION_NAME_INDEX_CORRUPT`，因为“name 索引不可信”才是调用方需要处理的语义。
func DecodeNameRecord(name string, data []byte) (NameRecord, error) {
	var record NameRecord
	if len(data) > MaxNameRecordBytes {
		return record, nameIndexCorruptError(name, "record-over-limit")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return record, nameIndexCorruptError(name, "empty-record")
	}
	if err := storage.DecodeVersionedJSON(data, &record, NameIndexSchemaVersion); err != nil {
		return record, nameIndexCorruptError(name, "record-schema-invalid")
	}
	if err := validateNameRecord(record); err != nil {
		return record, nameIndexCorruptError(name, "record-schema-invalid")
	}
	canonical, err := json.Marshal(record)
	if err != nil {
		return record, nameIndexCorruptError(name, "record-schema-invalid")
	}
	want, err := decodeJSONValue(canonical)
	if err != nil {
		return record, nameIndexCorruptError(name, "record-schema-invalid")
	}
	got, err := decodeJSONValue(data)
	if err != nil {
		return record, nameIndexCorruptError(name, "record-schema-invalid")
	}
	if firstDifference("$", want, got) != "" {
		return record, nameIndexCorruptError(name, "record-shape-mismatch")
	}
	if record.Name != name {
		// 文件路径与内容必须指向同一个 name；否则一次 name 查找可能命中另一个 Session 的映射。
		return record, nameIndexCorruptError(name, "record-name-mismatch")
	}
	return record, nil
}

// validateNameRecord 校验 name 记录的 schema。
func validateNameRecord(record NameRecord) error {
	c := &checker{}
	if record.SchemaVersion != NameIndexSchemaVersion {
		c.fail("$.schemaVersion")
	}
	c.name("$.name", record.Name)
	c.uuid("$.sessionId", record.SessionID)
	c.uuid("$.operationId", record.CreationOperationID)
	c.oneOf("$.phase", string(record.Phase), string(NamePhaseReserved), string(NamePhaseActive))
	c.timestamp("$.createdAt", record.CreatedAt)
	c.timestamp("$.updatedAt", record.UpdatedAt)
	if c.done() {
		return stateSchemaError(c.path, "")
	}
	if record.UpdatedAt < record.CreatedAt {
		return stateSchemaError("$.updatedAt", "")
	}
	return nil
}
