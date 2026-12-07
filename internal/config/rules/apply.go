package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"w2x/internal/config"
	"w2x/internal/storage"
)

// utf8BOM 是 UTF-8 文件开头的 byte order mark。
//
// 解码 apply 文件时剥离开头 BOM，避免编辑器添加 BOM 后 JSON 文件不可用。
// 大小上限仍按原始文件字节计算。
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ParseApplyJSON 严格解析 `rules apply` 的 JSON object。
//
// 输入根必须恰好是一个 plain JSON object：key 为 rule name，value 为 Whistle DSL string。解析
// 复用 internal/storage 的严格文档校验，因此重复 key（含 `\u0070pe` 这类转义后同名的 key）与
// 尾随内容都会失败，而不是让后一个值静默覆盖前一个。所有内容在返回前完成规范化与 limits 校验；
// 调用方拿到 Set 时不需要再做整批输入检查。
func ParseApplyJSON(data []byte, limits ...config.Limits) (Set, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Set{}, err
	}
	if len(data) > configured.Rules.ApplyFileBytes {
		return Set{}, limitError("applyFileBytes", configured.Rules.ApplyFileBytes)
	}
	// 先按原始字节校验 UTF-8：encoding/json 会把非法字节替换成 U+FFFD，若不提前拒绝，同一个
	// 文件会静默变成另一份 Rule value。
	if !utf8.Valid(data) {
		return Set{}, applyInvalidError(ApplyReasonInvalidUTF8)
	}
	payload := data
	if bytes.HasPrefix(payload, utf8BOM) {
		payload = payload[len(utf8BOM):]
	}

	var raw map[string]json.RawMessage
	if err := storage.DecodeStrictJSON(payload, &raw); err != nil {
		return Set{}, applyJSONError(err)
	}
	if raw == nil {
		// `null` 能解码进 map 且不报错，但根不是 object；它会和 `{}` 混淆，因此显式拒绝。
		return Set{}, applyInvalidError(ApplyReasonInvalidJSON)
	}

	// 严格文档校验仍在上面完成；第二次顺序读取只负责保留顶层 key 的出现顺序。
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if _, err := decoder.Token(); err != nil {
		return Set{}, applyJSONError(err)
	}
	items := make([]Rule, 0, len(raw))
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return Set{}, applyJSONError(err)
		}
		var encoded json.RawMessage
		if err := decoder.Decode(&encoded); err != nil {
			return Set{}, applyJSONError(err)
		}
		value, err := decodeApplyValue(encoded)
		if err != nil {
			return Set{}, err
		}
		items = append(items, Rule{Name: key.(string), Value: value, Priority: DefaultPriority, Sequence: uint64(len(items) + 1)})
	}
	return NewSet(items, configured)
}

// Apply 计算 replace 或 merge 后的单个目标 RuleSet。
//
// replace 把输入当作完整 desired state，输入未包含的既有 Rule 会被删除；merge 保留未出现的
// 既有 Rule，并用输入 block 整体覆盖同名 Rule。两种模式都只产生一个内容幂等结果，不逐条推进
// revision。输入 `{}` 在 replace 下清空、在 merge 下不改变。
func Apply(current Set, input Set, mode ApplyMode, limits ...config.Limits) (Mutation, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	current, err = CheckLimits(current, configured)
	if err != nil {
		return Mutation{}, err
	}
	input, err = CheckLimits(input, configured)
	if err != nil {
		return Mutation{}, err
	}
	ordered := EffectiveRules(input, LayerRecord)
	next := Set{LastSequence: current.LastSequence}
	switch mode {
	case ApplyReplace:
		// 比较生效结果而非序号绝对值：完全相同的 replace 必须继续保持内容幂等。
		effective := EffectiveRules(current, LayerRecord)
		same := len(effective) == len(ordered)
		if same {
			for i, rule := range ordered {
				if effective[i].Name != rule.Name || effective[i].Value != rule.Value || effective[i].Priority != DefaultPriority || !effective[i].Origin.IsZero() {
					same = false
					break
				}
			}
		}
		if same {
			return mutationFrom(current, current, configured.Rules)
		}
		for _, rule := range ordered {
			sequence, err := allocate(next.LastSequence)
			if err != nil {
				return Mutation{}, err
			}
			next.LastSequence = sequence
			rule.Priority = DefaultPriority
			rule.Sequence = sequence
			next.Rules = append(next.Rules, rule)
		}
	case ApplyMerge:
		next.Rules = append([]Rule(nil), current.Rules...)
		indices := make(map[string]int, len(next.Rules))
		for i, rule := range next.Rules {
			indices[rule.Name] = i
		}
		for _, rule := range ordered {
			if i, exists := indices[rule.Name]; exists {
				next.Rules[i].Value = rule.Value
				continue
			}
			sequence, err := allocate(next.LastSequence)
			if err != nil {
				return Mutation{}, err
			}
			next.LastSequence = sequence
			rule.Priority = DefaultPriority
			rule.Sequence = sequence
			next.Rules = append(next.Rules, rule)
		}
	default:
		return Mutation{}, fmt.Errorf("rules: unknown apply mode %q", mode)
	}
	return mutationFrom(current, next, configured.Rules)
}

// decodeApplyValue 要求一个 JSON value 是 string。
//
// 单独看首字节是必要的：encoding/json 把 `null` 解码进 string 字段会静默得到空串，那会把“类型
// 错误”伪装成“空 value”，错误原因也从 non-string-value 变成 blank。
func decodeApplyValue(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", applyInvalidError(ApplyReasonNonStringValue)
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", applyInvalidError(ApplyReasonNonStringValue)
	}
	return value, nil
}

// applyJSONError 把 storage 的严格解码错误折算成 apply 的稳定 reason。
//
// 只有诊断 reason 变化，category/code 始终是 usage + CLI_ARGUMENT_INVALID。
func applyJSONError(err error) error {
	var duplicate *storage.DuplicateKeyError
	if errors.As(err, &duplicate) {
		return applyInvalidError(ApplyReasonDuplicateKey)
	}
	if errors.Is(err, storage.ErrTrailingContent) {
		return applyInvalidError(ApplyReasonInvalidJSON)
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return applyInvalidError(ApplyReasonInvalidJSON)
	}
	// 目标类型是 map[string]json.RawMessage；能走到这里的类型错误只可能是根不是 object
	// （数组、标量），因此属于 invalid-json。value 的 string 判据在 decodeApplyValue 里。
	return applyInvalidError(ApplyReasonInvalidJSON)
}
