package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// EncodeState 输出 canonical session.json 文档。
//
// 输出字段顺序由各 variant 的结构体定义固定，末尾带一个换行。写入前先做完整语义校验与总大小校验，
// 因此不会出现“写了一半才发现超限”的持久化结果。
func EncodeState(state State) ([]byte, error) {
	if state == nil {
		return nil, stateSchemaError("$", "nil-state")
	}
	if err := ValidateState(state); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil, stateSchemaError("$", "unencodable-state")
	}
	document := make([]byte, 0, len(encoded)+1)
	document = append(document, encoded...)
	document = append(document, '\n')
	if len(document) > MaxStateBytes {
		return nil, stateSchemaError("$", "state-over-limit")
	}
	return document, nil
}

// DecodeState 严格解析 session.json。
//
// 校验层次依次执行：字节上限、文档级 JSON 严格性（重复 key/尾随内容）、版本分发、variant 精确字段
// 集合（未知字段与 variant 错配）、规范形状回比与语义校验（含 domain cap）。任一层失败都返回
// `SESSION_STATE_SCHEMA_INVALID`，不会把可疑状态交给调用方继续写回。
//
// 版本分发：当前版本直接解码；schemaVersion 2 没有 profile 字段，schemaVersion 1 有两个已交付形状（检查点 1 与检查点 2），按各自的
// 精确 wire 形状解码后在内存里升级（见 decodeKillingV1），不就地改写文件——下一次正常写入自然落成
// 当前版本。未知版本一律拒绝，绝不按猜测的 schema 解析后写回。
func DecodeState(data []byte) (State, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, stateSchemaError("$", "empty-document")
	}
	if len(data) > MaxStateBytes {
		return nil, stateSchemaError("$", "state-over-limit")
	}
	version, err := stateDocumentVersion(data)
	if err != nil {
		return nil, err
	}
	if version != StateSchemaVersion && version != StateSchemaVersionV1 && version != StateSchemaVersionV2 && version != StateSchemaVersionV3 {
		return nil, stateSchemaError("$.schemaVersion", "unsupported-version")
	}
	if version != StateSchemaVersion {
		var fields map[string]json.RawMessage
		if err := storage.DecodeStrictJSON(data, &fields); err != nil {
			return nil, decodeFailure(err)
		}
		if _, present := fields["profiles"]; present && version <= StateSchemaVersionV2 {
			return nil, stateSchemaError("$.profiles", "unknown-field")
		}
		var operation map[string]json.RawMessage
		if raw := fields["operation"]; raw != nil {
			if err := json.Unmarshal(raw, &operation); err == nil {
				if _, present := operation["profileSnapshot"]; present {
					return nil, stateSchemaError("$.operation.profileSnapshot", "unknown-field")
				}
				if _, present := operation["profiles"]; present && version <= StateSchemaVersionV2 {
					return nil, stateSchemaError("$.operation.profiles", "unknown-field")
				}
			}
		}
	}
	return decodeStateDocument(data, version)
}

// stateDocumentVersion 只读取 schemaVersion，用于在解码 variant 之前分发版本。
func stateDocumentVersion(data []byte) (int, error) {
	var envelope map[string]json.RawMessage
	if err := storage.DecodeStrictJSON(data, &envelope); err != nil {
		return 0, decodeFailure(err)
	}
	rawVersion, ok := envelope["schemaVersion"]
	if !ok {
		// 与 storage.DecodeVersionedJSON 的 ErrUnknownSchemaVersion 保持同一个稳定 reason：缺失与不支持
		// 都是“无法证明这是哪个 schema”，调用方只该拒绝写回。
		return 0, stateSchemaError("$.schemaVersion", "unsupported-version")
	}
	var version int
	if err := json.Unmarshal(rawVersion, &version); err != nil {
		return 0, stateSchemaError("$.schemaVersion", "unsupported-version")
	}
	return version, nil
}

// decodeStateDocument 按版本与 variant 判别字段解码，并完成形状回比与语义校验。
func decodeStateDocument(data []byte, version int) (State, error) {
	status, origin, err := stateDiscriminators(data)
	if err != nil {
		return nil, err
	}
	if version == StateSchemaVersionV1 && status == StatusKilling {
		// killing 是 v1 与 v2 字段可能不同的 variant（检查点 1 没有 config 槽位），按具体形状分发。
		return decodeKillingV1(data)
	}
	state, err := decodeStateVariant(data, status, origin, version)
	if err != nil {
		return nil, err
	}
	if version != StateSchemaVersion {
		// 旧 variant 不带 profile 字段：先按原版本逐值回比，再把版本号升到当前值；不改写原文件。
		if err := assertCanonicalShape(data, state); err != nil {
			return nil, err
		}
		state.Identity().SchemaVersion = StateSchemaVersion
		if err := ValidateState(state); err != nil {
			return nil, err
		}
		return state, nil
	}
	if err := ValidateState(state); err != nil {
		return nil, err
	}
	if err := assertCanonicalShape(data, state); err != nil {
		return nil, err
	}
	return state, nil
}

// stateDiscriminators 读取 status（needs-recovery 再读 origin）判别字段。
func stateDiscriminators(data []byte) (Status, RecoveryOrigin, error) {
	var envelope map[string]json.RawMessage
	if err := storage.DecodeStrictJSON(data, &envelope); err != nil {
		return "", "", decodeFailure(err)
	}
	rawStatus, ok := envelope["status"]
	if !ok {
		return "", "", stateSchemaError("$.status", "missing-discriminator")
	}
	var status string
	if err := json.Unmarshal(rawStatus, &status); err != nil {
		return "", "", stateSchemaError("$.status", "invalid-discriminator")
	}
	if Status(status) != StatusNeedsRecovery {
		return Status(status), "", nil
	}
	rawOrigin, ok := envelope["origin"]
	if !ok {
		return "", "", stateSchemaError("$.origin", "missing-discriminator")
	}
	var origin string
	if err := json.Unmarshal(rawOrigin, &origin); err != nil {
		return "", "", stateSchemaError("$.origin", "invalid-discriminator")
	}
	return Status(status), RecoveryOrigin(origin), nil
}

// decodeStateVariant 把文档严格解码到对应 variant 的当前 wire 类型。
//
// version 只影响 schemaVersion 的期望值：除 killing 外两个版本的 wire 字段相同，因此不需要为每个
// variant 维护两套类型。
func decodeStateVariant(
	data []byte,
	status Status,
	origin RecoveryOrigin,
	version int,
) (State, error) {
	switch status {
	case StatusCreating:
		var typed CreatingState
		if err := decodeVariant(data, &typed, version); err != nil {
			return nil, err
		}
		return &typed, nil
	case StatusStarting:
		var typed StartingState
		if err := decodeVariant(data, &typed, version); err != nil {
			return nil, err
		}
		return &typed, nil
	case StatusRunning:
		var typed RunningState
		if err := decodeVariant(data, &typed, version); err != nil {
			return nil, err
		}
		return &typed, nil
	case StatusStopping:
		var typed StoppingState
		if err := decodeVariant(data, &typed, version); err != nil {
			return nil, err
		}
		return &typed, nil
	case StatusStopped:
		var typed StoppedState
		if err := decodeVariant(data, &typed, version); err != nil {
			return nil, err
		}
		return &typed, nil
	case StatusKilling:
		var typed KillingState
		if err := decodeVariant(data, &typed, version); err != nil {
			return nil, err
		}
		return &typed, nil
	case StatusNeedsRecovery:
		// needs-recovery 由 origin 再判别：三个 origin 的字段集合不同，不能解码成同一个宽对象。
		switch origin {
		case RecoveryOriginNew:
			var typed RecoveringNewState
			if err := decodeVariant(data, &typed, version); err != nil {
				return nil, err
			}
			return &typed, nil
		case RecoveryOriginStart:
			var typed RecoveringStartState
			if err := decodeVariant(data, &typed, version); err != nil {
				return nil, err
			}
			return &typed, nil
		case RecoveryOriginStop:
			var typed RecoveringStopState
			if err := decodeVariant(data, &typed, version); err != nil {
				return nil, err
			}
			return &typed, nil
		default:
			return nil, stateSchemaError("$.origin", "unknown-origin")
		}
	default:
		return nil, stateSchemaError("$.status", "unknown-status")
	}
}

// decodeVariant 把文档严格解码到一个具体 variant，并要求 schemaVersion 等于 version。
func decodeVariant(data []byte, target any, version int) error {
	if err := storage.DecodeVersionedJSON(data, target, version); err != nil {
		return decodeFailure(err)
	}
	return nil
}

// 检查点 1 的 v1 killing 精确 wire 形状（检查点 2 的形状直接复用当前类型，见
// decodeKillingCheckpoint2）。
//
// 检查点 1（提交 1054aac）交付的 killing variant 与当前版本的差异只有两处：`resources` 没有
// `config` 槽位（检查点 1 的 kill 没有配置删除批次），`activeRound` 只能是 null（那时还没有 Round）。
// 用独立的 wire 类型而不是放宽当前版本的校验，才能同时做到：
//   - v1 出现 `config` 或非 null `activeRound` 仍是未知字段/非法值，按 schema 无效拒绝；
//   - 重新编码逐字节比较按 v1 形状进行，缺失字段或数组写成 null 依旧无法通过。
//
// 嵌套的 storage/run/candidate 等子结构在两个版本间完全一致，直接复用当前类型。

// killingStateV1 是 schemaVersion 1 的 killing variant。
type killingStateV1 struct {
	Meta
	// Status 固定为 killing。
	Status Status `json:"status"`
	// Operation 是检查点 1 的 kill operation 证据（resources 没有 config）。
	Operation killOperationV1 `json:"operation"`
	// Residuals 是有界残留。
	Residuals []Residual `json:"residuals"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// killOperationV1 是 schemaVersion 1 的 kill operation 证据。
type killOperationV1 struct {
	// Kind 固定为 kill。
	Kind string `json:"kind"`
	// OperationID 是本次 kill 操作 ID。
	OperationID string `json:"operationId"`
	// ReceiptID 是 kill 回执 ID。
	ReceiptID string `json:"receiptId"`
	// Stage 是 kill 阶段。
	Stage KillStage `json:"stage"`
	// Target 是 kill 目标证据。
	Target KillingTarget `json:"target"`
	// ActiveRound 在检查点 1 只能是 null。
	ActiveRound nullOnly `json:"activeRound"`
	// Resources 是各资源类别的清理进度；没有 config 槽位。
	Resources killResourcesV1 `json:"resources"`
}

// killResourcesV1 是 schemaVersion 1 的资源类别进度。
type killResourcesV1 struct {
	Process           KillResourceStatus `json:"process"`
	Sidecars          KillResourceStatus `json:"sidecars"`
	Storage           KillResourceStatus `json:"storage"`
	Runtime           KillResourceStatus `json:"runtime"`
	Operations        KillResourceStatus `json:"operations"`
	State             KillResourceStatus `json:"state"`
	WorkspaceBindings KillResourceStatus `json:"workspaceBindings"`
}

// nullOnly 只接受 JSON null。
//
// 用于 v1 killing 的 activeRound：检查点 1 还没有 Round，非 null 说明写者不是任何已交付的二进制，
// 不能当成“后来者写入的兼容文档”接受。
type nullOnly struct{}

// MarshalJSON 输出 null。
func (nullOnly) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

// UnmarshalJSON 拒绝 null 之外的任何值。
func (*nullOnly) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) != "null" {
		return errors.New("session: v1 activeRound must be null")
	}
	return nil
}

// decodeKillingV1 读取一份已交付的 v1 killing variant，并在内存里升级成当前版本。
//
// v1 有两个已交付的检查组形状：检查点 1 的 `resources` 没有 `config`，检查点 2 的已带上 `config`
// （其余字段与当前版本相同）。形状按文件里有没有 `config` 键分发，两种情况各自按自己的 wire 形状
// 严格解码与回比，因此“混用形状”的文档（例如带 config 但 activeRound 不合当前 union）照旧拒绝。
func decodeKillingV1(data []byte) (State, error) {
	if hasKillingConfigSlot(data) {
		return decodeKillingCheckpoint2(data)
	}
	return decodeKillingCheckpoint1(data)
}

// hasKillingConfigSlot 判断 v1 killing 文档的 `operation.resources` 是否带 config 键。
//
// 只做形状分发，不承担校验：解析失败时返回 false，让后续的严格 variant 解码给出稳定错误路径。
// 重复 key 由 DecodeStrictJSON 在文档级与 variant 解码阶段拒绝。
func hasKillingConfigSlot(data []byte) bool {
	var envelope map[string]json.RawMessage
	if err := storage.DecodeStrictJSON(data, &envelope); err != nil {
		return false
	}
	var operation map[string]json.RawMessage
	if err := json.Unmarshal(envelope["operation"], &operation); err != nil {
		return false
	}
	var resources map[string]json.RawMessage
	if err := json.Unmarshal(operation["resources"], &resources); err != nil {
		return false
	}
	_, present := resources["config"]
	return present
}

// decodeKillingCheckpoint2 读取检查点 2 写出的 killing variant。
//
// 检查点 2 的 killing wire 形状与当前版本完全相同，只是 schemaVersion 仍是 1：按当前类型逐字节回比
// 后把版本号升到当前值，`resources.config` 与 `operation.activeRound` 原样保留（它们就是检查点 2
// 已确认的清理进度与 aborting fence）。
func decodeKillingCheckpoint2(data []byte) (State, error) {
	var raw KillingState
	if err := decodeVariant(data, &raw, StateSchemaVersionV1); err != nil {
		return nil, err
	}
	if err := assertCanonicalShape(data, &raw); err != nil {
		return nil, err
	}
	raw.Meta.SchemaVersion = StateSchemaVersion
	state := raw
	if err := ValidateState(&state); err != nil {
		return nil, err
	}
	return &state, nil
}

// decodeKillingCheckpoint1 读取检查点 1 写出的 killing variant，并在内存里升级成当前版本。
//
// 升级规则只有一条：检查点 1 的 `resources` 没有 `config`，升级成 `pending`。检查点 1 的 kill 没有
// config 批次，而 killing state 仍存在说明 kill 还没走到删除 state 的那一刻；重试时 config 批次会发现
// 配置子树不存在、记为 verified-absent，然后继续 state 批次，因此 pending 是唯一说得清的事实。
// 不填 deleted/absent：那会把“没有验证过”写成已验证。
func decodeKillingCheckpoint1(data []byte) (State, error) {
	var raw killingStateV1
	if err := decodeVariant(data, &raw, StateSchemaVersionV1); err != nil {
		return nil, err
	}
	if err := assertCanonicalShape(data, &raw); err != nil {
		return nil, err
	}
	meta := raw.Meta
	meta.SchemaVersion = StateSchemaVersion
	state := &KillingState{
		Meta:   meta,
		Status: raw.Status,
		Operation: KillOperation{
			Kind:        raw.Operation.Kind,
			OperationID: raw.Operation.OperationID,
			ReceiptID:   raw.Operation.ReceiptID,
			Stage:       raw.Operation.Stage,
			Target:      raw.Operation.Target,
			ActiveRound: nil,
			Resources: KillResources{
				Process:           raw.Operation.Resources.Process,
				Sidecars:          raw.Operation.Resources.Sidecars,
				Storage:           raw.Operation.Resources.Storage,
				Runtime:           raw.Operation.Resources.Runtime,
				Operations:        raw.Operation.Resources.Operations,
				Config:            KillResourcePending,
				State:             raw.Operation.Resources.State,
				WorkspaceBindings: raw.Operation.Resources.WorkspaceBindings,
			},
		},
		Residuals:    raw.Residuals,
		FailureAudit: raw.FailureAudit,
	}
	if err := ValidateState(state); err != nil {
		return nil, err
	}
	return state, nil
}

// decodeFailure 把底层 JSON 错误折算成 schema 错误，尽量保留可安全公开的字段名。
func decodeFailure(err error) *protocol.Error {
	var duplicate *storage.DuplicateKeyError
	if errors.As(err, &duplicate) {
		return stateSchemaError("$", "duplicate-key")
	}
	if errors.Is(err, storage.ErrUnknownSchemaVersion) {
		return stateSchemaError("$.schemaVersion", "unsupported-version")
	}
	if errors.Is(err, storage.ErrTrailingContent) {
		return stateSchemaError("$", "trailing-content")
	}
	// encoding/json 的 unknown field 错误带字段名；只取名字，不回显原文其余部分。
	if field, ok := unknownFieldName(err); ok {
		return stateSchemaError("$."+field, "unknown-field")
	}
	return stateSchemaError("$", "malformed-document")
}

// unknownFieldName 从 encoding/json 的错误里取出未知字段名。
func unknownFieldName(err error) (string, bool) {
	const marker = `unknown field "`
	message := err.Error()
	index := strings.Index(message, marker)
	if index < 0 {
		return "", false
	}
	rest := message[index+len(marker):]
	end := strings.Index(rest, `"`)
	if end <= 0 {
		return "", false
	}
	return rest[:end], true
}

// assertCanonicalShape 校验“必需字段齐全且形状规范”。
//
// 做法是把已解码对象重新编码成 canonical JSON，再与输入逐值比较：缺字段会让 canonical 出现一个输入
// 里没有的键（例如漏写 `failureAudit`、把数组写成 null 而 canonical 是 `[]`），从而被这里拒绝。
// 未知字段已在解码阶段拒绝，这里只需报告第一处差异，便于定位。
func assertCanonicalShape(data []byte, value any) error {
	canonical, err := json.Marshal(value)
	if err != nil {
		return stateSchemaError("$", "unencodable-state")
	}
	want, err := decodeJSONValue(canonical)
	if err != nil {
		return stateSchemaError("$", "unencodable-state")
	}
	got, err := decodeJSONValue(data)
	if err != nil {
		return stateSchemaError("$", "malformed-document")
	}
	if difference := firstDifference("$", want, got); difference != "" {
		return stateSchemaError(difference, "shape-mismatch")
	}
	return nil
}

// decodeJSONValue 把文档解码成保留数字原文的通用 JSON 值。
func decodeJSONValue(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// firstDifference 递归比较两个 JSON 值，返回第一处差异的路径；相等返回空串。
func firstDifference(path string, want, got any) string {
	switch wanted := want.(type) {
	case map[string]any:
		actual, ok := got.(map[string]any)
		if !ok {
			return path
		}
		for key, value := range wanted {
			other, present := actual[key]
			if !present {
				// canonical 里有、输入里没有：必需字段缺失。
				return path + "." + key
			}
			if difference := firstDifference(path+"."+key, value, other); difference != "" {
				return difference
			}
		}
		for key := range actual {
			if _, present := wanted[key]; !present {
				return path + "." + key
			}
		}
		return ""
	case []any:
		actual, ok := got.([]any)
		if !ok || len(actual) != len(wanted) {
			return path
		}
		for index := range wanted {
			if difference := firstDifference(indexedPath(path, index), wanted[index], actual[index]); difference != "" {
				return difference
			}
		}
		return ""
	case json.Number:
		actual, ok := got.(json.Number)
		if !ok || actual.String() != wanted.String() {
			return path
		}
		return ""
	default:
		if want != got {
			return path
		}
		return ""
	}
}
