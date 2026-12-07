package capture

import (
	"strconv"
	"strings"
)

// FieldName 是过滤器可读字段的闭合集合。
//
// 名字与 Whistle 过滤 DSL 的字段一致，但本包只负责“从规范化 capture 取出该字段的文本事实”，
// 不实现 DSL 解析、布尔组合或三值逻辑——那是过滤器的职责。
type FieldName string

const (
	FieldURL             FieldName = "url"
	FieldDomain          FieldName = "domain"
	FieldMethod          FieldName = "method"
	FieldStatus          FieldName = "status"
	FieldRequestHeaders  FieldName = "req.headers"
	FieldResponseHeaders FieldName = "res.headers"
	FieldRequestBody     FieldName = "req.body"
	FieldResponseBody    FieldName = "res.body"
)

// FieldState 是一次字段读取的可用性三态。
type FieldState uint8

const (
	// FieldAvailable 表示拿到的是完整、可下结论的字段文本。
	FieldAvailable FieldState = iota
	// FieldTruncated 表示字段文本只是前缀：匹配成功仍成立，匹配失败不能断言 false。
	FieldTruncated
	// FieldUnavailable 表示该字段当前没有可读文本（缺失、不可用或尚未产生）。
	FieldUnavailable
)

// FieldValue 是过滤器可读的一个字段事实。
type FieldValue struct {
	Text  string
	State FieldState
}

// Field 读取过滤器需要的字段事实。
//
// 返回 ok=false 表示字段名不属于闭合集合，调用方应报内部错误而不是静默当不可用：把拼错的
// 字段名当 unknown 会让整条过滤条件永远不匹配，且没有任何诊断。
//
// 正文使用 replacement decoding（非法 UTF-8 字节折叠成 U+FFFD），因为过滤只需要“像不像”；
// 投影必须逐字节忠实，走的是另一条路径。
func (c Capture) Field(name FieldName) (FieldValue, bool) {
	switch name {
	case FieldURL:
		return nullableField(c.URL), true
	case FieldDomain:
		return nullableField(c.Domain), true
	case FieldMethod:
		return nullableField(c.Method), true
	case FieldStatus:
		if c.Status == nil {
			return FieldValue{State: FieldUnavailable}, true
		}
		return FieldValue{Text: strconv.Itoa(*c.Status), State: FieldAvailable}, true
	case FieldRequestHeaders:
		return headerField(c.Request.Headers), true
	case FieldResponseHeaders:
		if c.Response == nil {
			return FieldValue{State: FieldUnavailable}, true
		}
		return headerField(c.Response.Headers), true
	case FieldRequestBody:
		return bodyField(c.Request.Body), true
	case FieldResponseBody:
		if c.Response == nil {
			return FieldValue{State: FieldUnavailable}, true
		}
		return bodyField(c.Response.Body), true
	default:
		return FieldValue{}, false
	}
}

func nullableField(value *string) FieldValue {
	if value == nil {
		return FieldValue{State: FieldUnavailable}
	}
	return FieldValue{Text: *value, State: FieldAvailable}
}

// headerField 把有序条目拼成 `name: value` 行。
//
// 与 Whistle 过滤语义一致：匹配对象是所有 header 行拼起来的文本，重复 header 各自成行。
func headerField(block HeaderBlock) FieldValue {
	if block.State != HeaderAvailable {
		return FieldValue{State: FieldUnavailable}
	}
	lines := make([]string, 0, len(block.Entries))
	for _, entry := range block.Entries {
		lines = append(lines, entry.Name+": "+entry.Value)
	}
	state := FieldAvailable
	if block.Truncated {
		state = FieldTruncated
	}
	return FieldValue{Text: strings.Join(lines, "\n"), State: state}
}

// bodyField 返回正文的过滤视图。
//
// absent 只说明本条记录没有 payload，不构成“已完整检查为空”的证据；in-flight 同样不能排除
// 后续正文。因此 absent/unavailable/invalid-base64 都是 unavailable，只有已存字节可读时才
// 给出 available/truncated。
func bodyField(body Body) FieldValue {
	switch body.State {
	case BodyEmpty, BodyAvailable, BodyTruncated:
	default:
		return FieldValue{State: FieldUnavailable}
	}
	if body.Payload == nil {
		return FieldValue{State: FieldUnavailable}
	}
	state := FieldAvailable
	if body.State == BodyTruncated {
		state = FieldTruncated
	}
	return FieldValue{Text: strings.ToValidUTF8(string(body.Payload.Bytes), "\uFFFD"), State: state}
}
