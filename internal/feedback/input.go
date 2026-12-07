//go:build personal

package feedback

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// inputFields 是严格 schema 的字段顺序。
//
// 顺序同时决定“多个字段同时非法时报告哪一个”，保证同一份输入总是得到同一个错误，而不是随 map
// 迭代顺序漂移。
var inputFields = []string{
	"type", "summary", "expected", "actual", "reproduction",
	"errorCode", "sessionId", "command", "impact",
}

// knownInputField 判断 key 是否属于 feedback schema。
func knownInputField(key string) bool {
	for _, field := range inputFields {
		if key == field {
			return true
		}
	}
	return false
}

// ParseInput 严格解析并校验一份 feedback 输入。
//
// 失败一律返回 FEEDBACK_INPUT_INVALID（usage，exit 2），details 只放字段名、稳定原因和上限：
// 不回显字段取值、文件名或原文，避免把凭据/正文带进错误输出。成功返回的 Input 已规范化：可选字段
// 缺省为空串，type 已校验为封闭枚举。
func ParseInput(data []byte) (Input, error) {
	if len(data) > MaxInputBytes {
		return Input{}, NewInputError("", "too-large", protocol.Object{"limitBytes": MaxInputBytes})
	}
	if !utf8.Valid(data) {
		return Input{}, NewInputError("", "invalid-utf8", nil)
	}
	// 文档级严格性（重复 key、尾随内容、嵌套深度、空文档）由 storage 的严格解码统一负责。
	var raw map[string]json.RawMessage
	if err := storage.DecodeStrictJSON(data, &raw); err != nil {
		var duplicate *storage.DuplicateKeyError
		if errors.As(err, &duplicate) {
			return Input{}, NewInputError(safeFieldName(duplicate.Key), "duplicate", nil)
		}
		return Input{}, NewInputError("", "malformed-json", nil)
	}

	// 未知字段不静默丢弃：Agent 拼错字段名时必须知道本次反馈没有被保存。
	unknown := make([]string, 0)
	for key := range raw {
		if !knownInputField(key) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return Input{}, NewInputError(safeFieldName(unknown[0]), "unknown", nil)
	}

	values := make(map[string]*string, len(raw))
	for _, field := range inputFields {
		value, ok := raw[field]
		if !ok {
			continue
		}
		// 每一层都必须是 JSON 字符串；null 与缺失等价，数字/布尔/对象/数组按类型错误拒绝。
		var decoded *string
		if err := json.Unmarshal(value, &decoded); err != nil {
			return Input{}, NewInputError(field, "type", nil)
		}
		if decoded != nil {
			values[field] = decoded
		}
	}

	feedbackType, err := requiredString(values, "type", 0)
	if err != nil {
		return Input{}, err
	}
	switch feedbackType {
	case TypeMissingFeature, TypeProblem, TypeWorkflow:
	default:
		return Input{}, NewInputError("type", "unsupported", nil)
	}
	summary, err := requiredString(values, "summary", maxSummaryRunes)
	if err != nil {
		return Input{}, err
	}
	expected, err := requiredString(values, "expected", maxExpectedRunes)
	if err != nil {
		return Input{}, err
	}
	actual, err := requiredString(values, "actual", maxActualRunes)
	if err != nil {
		return Input{}, err
	}
	reproduction, err := optionalString(values, "reproduction", maxReproductionRunes)
	if err != nil {
		return Input{}, err
	}
	errorCode, err := optionalString(values, "errorCode", maxErrorCodeRunes)
	if err != nil {
		return Input{}, err
	}
	sessionID, err := optionalString(values, "sessionId", 0)
	if err != nil {
		return Input{}, err
	}
	if sessionID != "" && !storage.IsUUIDv4(sessionID) {
		// 只校验语法：sessionId 是报告上下文，不读 Session，也不要求该 Session 仍然存在。
		return Input{}, NewInputError("sessionId", "invalid-uuid", nil)
	}
	command, err := optionalString(values, "command", maxCommandRunes)
	if err != nil {
		return Input{}, err
	}
	impact, err := optionalString(values, "impact", maxImpactRunes)
	if err != nil {
		return Input{}, err
	}
	return Input{
		Type:         feedbackType,
		Summary:      summary,
		Expected:     expected,
		Actual:       actual,
		Reproduction: reproduction,
		ErrorCode:    errorCode,
		SessionID:    sessionID,
		Command:      command,
		Impact:       impact,
	}, nil
}

// requiredString 校验必填字符串字段：必须出现、非纯空白、且不超过字符上限。
func requiredString(values map[string]*string, field string, maxRunes int) (string, error) {
	value, ok := values[field]
	if !ok {
		return "", NewInputError(field, "missing", nil)
	}
	return checkedString(field, *value, maxRunes)
}

// optionalString 校验可选字符串字段：缺失返回空串；出现时不能是空串或纯空白。
//
// 把“出现但为空”按错误拒绝，避免记录里出现一个没有信息量的空字段；Agent 想省略时直接不写该 key。
func optionalString(values map[string]*string, field string, maxRunes int) (string, error) {
	value, ok := values[field]
	if !ok {
		return "", nil
	}
	return checkedString(field, *value, maxRunes)
}

// checkedString 做与字段位置无关的通用校验。
func checkedString(field, value string, maxRunes int) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", NewInputError(field, "empty", nil)
	}
	if maxRunes > 0 && utf8.RuneCountInString(value) > maxRunes {
		return "", NewInputError(field, "too-long", protocol.Object{"limitCharacters": maxRunes})
	}
	return value, nil
}

// safeFieldName 把文档里的原始 key 收敛成可安全回显的字段名。
//
// 未知 key 完全由输入控制，可能是超长字符串或控制字符；超过 64 个字符或含控制字符时不再回显具体
// 字段名，只保留 reason=unknown，避免错误输出被输入撑大。已知字段名都很短，不受影响。
func safeFieldName(key string) string {
	if utf8.RuneCountInString(key) > 64 {
		return ""
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return key
}
