package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"w2x/internal/session"
	"w2x/internal/storage"
)

// BindingSchemaVersion 是 forward binding 唯一的 schema 版本。
const BindingSchemaVersion = 1

// Binding 是 `workspaces/<hash>/attachment.json` 的精确内容。
//
// 它只保存 non-secret pointer：真正的 state、端口、storage、PID 与 nonce 仍只存在
// `sessions/<uuid>/session.json`。字段顺序即 canonical JSON 顺序，也是 digest 的输入。
type Binding struct {
	// SchemaVersion 固定为 1。
	SchemaVersion int `json:"schemaVersion"`
	// BindingID 是一次 workspace 绑定的不可变 UUID v4。
	BindingID string `json:"bindingId"`
	// WorkspacePath 是绑定时的 canonical workspace 路径。
	WorkspacePath string `json:"workspacePath"`
	// WorkspaceHash 是 WorkspacePath 的 SHA-256。
	WorkspaceHash string `json:"workspaceHash"`
	// SessionID 是绑定的不可变 Session UUID。
	SessionID string `json:"sessionId"`
	// SessionName 是绑定时的 Session name（display snapshot，解析时仍以 state 为准）。
	SessionName string `json:"sessionName"`
	// AttachedAt 是 attachment 提交时间（canonical UTC 毫秒）。
	AttachedAt string `json:"attachedAt"`
}

// ValidateBinding 校验 binding 的封闭语法与自身一致性。
//
// 它要求 workspaceHash 与 workspacePath 重新计算的结果完全一致：把“record 说它属于 X”当成
// 事实会让 hash 碰撞或手工改写的记录被当作合法绑定。
func ValidateBinding(b Binding) error {
	if b.SchemaVersion != BindingSchemaVersion {
		return bindingCorruptError("binding-schema-version")
	}
	if !session.ValidSessionID(b.BindingID) {
		return bindingCorruptError("binding-id")
	}
	if err := validatePathSyntax(b.WorkspacePath); err != nil {
		return err
	}
	hash, err := Hash(b.WorkspacePath)
	if err != nil {
		return err
	}
	if hash != b.WorkspaceHash {
		return bindingCorruptError("workspace-hash-mismatch")
	}
	if !session.ValidSessionID(b.SessionID) {
		return bindingCorruptError("binding-session-id")
	}
	if !session.ValidSessionName(b.SessionName) {
		return bindingCorruptError("binding-session-name")
	}
	if !session.ValidTimestamp(b.AttachedAt) {
		return bindingCorruptError("binding-attached-at")
	}
	return nil
}

// EncodeBinding 输出 canonical binding 文档（末尾一个换行）。
//
// 写出前先做完整校验与 8 KiB 上限检查，避免持久化一个 reader 一定会拒绝的记录。
func EncodeBinding(b Binding) ([]byte, error) {
	if err := ValidateBinding(b); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(b)
	if err != nil {
		return nil, bindingCorruptError("binding-unencodable")
	}
	document := append(encoded, '\n')
	if len(document) > MaxBindingBytes {
		return nil, bindingCorruptError("binding-over-limit")
	}
	return document, nil
}

// DecodeBinding 严格解析 binding，并要求它与所在 hash 目录/当前 candidate 一致。
//
// expected 是读取方根据 candidate 路径重新计算出的 canonical identity；record 的 path、hash
// 与目录 hash 三者必须同时相等，否则视为损坏而不是“跳过这一层继续找父级”。
func DecodeBinding(data []byte, expected Canonical) (Binding, error) {
	if len(data) > MaxBindingBytes {
		return Binding{}, bindingCorruptError("binding-over-limit")
	}
	if err := expected.Validate(); err != nil {
		return Binding{}, err
	}
	var parsed Binding
	if err := storage.DecodeVersionedJSON(data, &parsed, BindingSchemaVersion); err != nil {
		return Binding{}, bindingCorruptError("binding-schema")
	}
	if err := ValidateBinding(parsed); err != nil {
		return Binding{}, err
	}
	if parsed.WorkspacePath != expected.Path || parsed.WorkspaceHash != expected.Hash {
		return Binding{}, bindingCorruptError("binding-workspace-mismatch")
	}
	return parsed, nil
}

// BindingDigest 返回 binding 的 canonical 摘要。
//
// nil 精确表示“文件应当 absent”，因此返回值也是指针：journal 用 null 与 digest 区分
// “删除”和“写入某份内容”，不会让空字符串与 absent 混为一谈。
func BindingDigest(b *Binding) (*string, error) {
	if b == nil {
		return nil, nil
	}
	document, err := EncodeBinding(*b)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(document)
	digest := hex.EncodeToString(sum[:])
	return &digest, nil
}

// SameBinding 判断两份 binding 逐字段相同；journal replay 用它避免把“内容等价但字段顺序不同”
// 当成不同 authority。
func SameBinding(left, right *Binding) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.SchemaVersion != right.SchemaVersion ||
		left.BindingID != right.BindingID ||
		left.WorkspacePath != right.WorkspacePath ||
		left.WorkspaceHash != right.WorkspaceHash ||
		left.SessionID != right.SessionID ||
		left.SessionName != right.SessionName ||
		left.AttachedAt != right.AttachedAt {
		return false
	}
	return true
}

// ProjectAttachment 把 binding 投影成 session state 里的反向索引条目。
func ProjectAttachment(b Binding) session.Attachment {
	return session.Attachment{
		BindingID:     b.BindingID,
		WorkspacePath: b.WorkspacePath,
		WorkspaceHash: b.WorkspaceHash,
		AttachedAt:    b.AttachedAt,
	}
}

// ProjectWorkspaceAttachment 把 binding 投影成目标解析端口使用的只读快照。
func ProjectWorkspaceAttachment(b Binding) session.WorkspaceAttachment {
	return session.WorkspaceAttachment{
		BindingID:     b.BindingID,
		SessionID:     b.SessionID,
		SessionName:   b.SessionName,
		WorkspacePath: b.WorkspacePath,
		WorkspaceHash: b.WorkspaceHash,
		AttachedAt:    b.AttachedAt,
	}
}

// DigestOfState 返回 session state 的 canonical 摘要。
//
// journal 的 expected/final digest 与 kill 的 claim digest 必须出自同一个 canonical 编码：
// 两个 authority 各写一套序列化会让“同一份 state 算出两个 digest”。
func DigestOfState(state session.State) (string, error) {
	document, err := session.EncodeState(state)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(document)
	return hex.EncodeToString(sum[:]), nil
}
