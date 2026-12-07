// Package projection 把规范化 capture 投影成 traffic 命令的公开 `selected` 形状。
//
// 职责边界：本包只做“选哪些字段、每个字段长什么样、单 item 超预算时怎样降级”。它不读
// Whistle、不实现过滤、不决定 source/observation，也不管 JSON 聚合或 NDJSON 输出路径。
//
// 未选择的字段必须省略而不是输出 null 占位：轨迹投影是命令的真实输出预算，用 null 占位会让
// Agent 误以为字段存在但值为空。
package projection

import (
	"strings"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
)

// Field 是 search/wait/detail 共用的公开投影字段。
type Field string

const (
	FieldSummary    Field = "summary"
	FieldURL        Field = "url"
	FieldTiming     Field = "timing"
	FieldReqHeaders Field = "req.headers"
	FieldReqBody    Field = "req.body"
	FieldResHeaders Field = "res.headers"
	FieldResBody    Field = "res.body"
	FieldRules      Field = "rules"
)

// fieldAliases 是投影字段的历史别名。
//
// `rules` 的公开输出名是 matchedRules，因此接受同名的 --select 值；只做这一条映射，不再
// 引入 request.headers 之类的第二种写法。
var fieldAliases = map[string]Field{
	"matchedRules": FieldRules,
}

// searchWaitFields 是 search/wait/detail 的闭合字段集合，顺序即错误 details.supported 的顺序。
var searchWaitFields = [...]Field{
	FieldSummary,
	FieldURL,
	FieldTiming,
	FieldReqHeaders,
	FieldReqBody,
	FieldResHeaders,
	FieldResBody,
	FieldRules,
}

// replayFields 是 replay 的独立字段子集。
//
// replay 只重建响应投影：请求事实由 source 决定，不能通过 --select 改变。
var replayFields = [...]Field{
	FieldSummary,
	FieldResHeaders,
	FieldResBody,
}

// searchDefault 是 search/wait 未显式 --select 时的最小安全预设。
var searchDefault = []Field{FieldSummary}

// detailDefault 刻意排除正文，避免详情命令无意读取或输出敏感大字段。
var detailDefault = []Field{
	FieldSummary,
	FieldTiming,
	FieldReqHeaders,
	FieldResHeaders,
	FieldRules,
}

// replayDefault 保留可再次观察的响应事实，不含请求投影。
var replayDefault = []Field{FieldResHeaders, FieldResBody}

// UseCase 是会决定默认投影的读取用例。
type UseCase string

const (
	UseCaseSearch UseCase = "search"
	UseCaseWait   UseCase = "wait"
	UseCaseDetail UseCase = "detail"
)

// CodeProjectionFieldUnknown 是未知 --select 值的稳定 usage 错误码。
const CodeProjectionFieldUnknown = "PROJECTION_FIELD_UNKNOWN"

// SupportedFields 返回 search/wait/detail 允许的投影字段（副本）。
func SupportedFields() []Field {
	out := make([]Field, len(searchWaitFields))
	copy(out, searchWaitFields[:])
	return out
}

// ReplaySupportedFields 返回 replay 允许的投影字段（副本）。
func ReplaySupportedFields() []Field {
	out := make([]Field, len(replayFields))
	copy(out, replayFields[:])
	return out
}

// Default 返回某个读取用例在未提供 --select 时的默认投影（副本）。
//
// 返回值可以被调用方修改而不影响其他用例：默认预设不能被命令层就地改写。
func Default(useCase UseCase) []Field {
	var defaults []Field
	switch useCase {
	case UseCaseSearch:
		defaults = searchDefault
	case UseCaseWait:
		defaults = searchDefault
	case UseCaseDetail:
		defaults = detailDefault
	default:
		return nil
	}
	out := make([]Field, len(defaults))
	copy(out, defaults)
	return out
}

// Resolve 校验并去重一次 --select。
//
// supplied 为 nil 表示调用方没有传 --select，使用 defaults；非 nil（包括空切片）完全替代默认
// 预设，不与默认项合并。重复字段按首次出现保序去重，未知字段返回 usage
// PROJECTION_FIELD_UNKNOWN。校验是纯函数，调用方必须在读取 source 之前调用它，这样非法输入
// 不会产生任何读取副作用。
func Resolve(supplied []string, defaults []Field) ([]Field, error) {
	fields := defaults
	if supplied != nil {
		fields = make([]Field, 0, len(supplied))
		for _, raw := range supplied {
			field := Field(raw)
			if alias, ok := fieldAliases[raw]; ok {
				field = alias
			}
			fields = append(fields, field)
		}
	}
	return dedupeFields(fields, searchWaitFields[:])
}

// ResolveReplay 校验并去重 replay 的 --select。
//
// replay 的字段子集与 search/detail 不同，因此单独校验：接受 req.body 会让调用方以为改了请求
// 重建方式，实际只会得到一个空 response。
func ResolveReplay(supplied []string) ([]Field, error) {
	fields := replayDefault
	if supplied != nil {
		fields = make([]Field, 0, len(supplied))
		for _, raw := range supplied {
			fields = append(fields, Field(raw))
		}
	}
	return dedupeFields(fields, replayFields[:])
}

// dedupeFields 校验字段属于闭合集合，并按首次出现保序去重。
func dedupeFields(fields []Field, supported []Field) ([]Field, error) {
	selected := make([]Field, 0, len(fields))
	seen := make(map[Field]bool, len(fields))
	for _, field := range fields {
		if !containsField(supported, field) {
			return nil, unknownFieldError(field, supported)
		}
		if seen[field] {
			continue
		}
		seen[field] = true
		selected = append(selected, field)
	}
	return selected, nil
}

func containsField(supported []Field, field Field) bool {
	for _, candidate := range supported {
		if candidate == field {
			return true
		}
	}
	return false
}

func unknownFieldError(field Field, supported []Field) error {
	names := make([]string, len(supported))
	for index, candidate := range supported {
		names[index] = string(candidate)
	}
	return protocol.NewError(protocol.CategoryUsage, CodeProjectionFieldUnknown,
		"Unknown traffic projection field",
		protocol.Object{"field": string(field), "supported": names})
}

// Summary 是请求的稳定网络事实视图。
type Summary struct {
	Method     *string `json:"method"`
	URL        *string `json:"url"`
	Status     *int    `json:"status"`
	ClientIP   *string `json:"clientIp"`
	StartedAt  string  `json:"startedAt"`
	EndedAt    *string `json:"endedAt"`
	DurationMs *int64  `json:"durationMs"`
}

// URL 是 URL 原文与可证明的域名。
type URL struct {
	URL    *string `json:"url"`
	Domain *string `json:"domain"`
}

// Timing 是请求生命周期时间与 Whistle 实际提供的阶段耗时。
type Timing struct {
	StartedAt  string                `json:"startedAt"`
	EndedAt    *string               `json:"endedAt"`
	DurationMs *int64                `json:"durationMs"`
	Phases     []capture.TimingEntry `json:"phases"`
}

// HeaderBlock 是公开的 header/trailer 块，保留重复 header 的有序条目。
type HeaderBlock struct {
	State     capture.HeaderState   `json:"state"`
	Entries   []capture.HeaderEntry `json:"entries"`
	Truncated bool                  `json:"truncated"`
}

// Headers 同时表达一侧的 headers 与 trailers。
type Headers struct {
	Headers  HeaderBlock `json:"headers"`
	Trailers HeaderBlock `json:"trailers"`
}

// Encoding 是公开正文的编码，不代表内部 payload 字段。
type Encoding string

const (
	EncodingUTF8   Encoding = "utf8"
	EncodingBase64 Encoding = "base64"
)

// Body 是正文字节的公开编码视图。
//
// encoding/data 只在已存字节可读时非 nil；storedBytes/totalBytes 与截断事实不因编码选择而
// 改变，消费者必须同时处理 utf8 与 base64 两种编码。
type Body struct {
	State       capture.BodyState `json:"state"`
	Encoding    *Encoding         `json:"encoding"`
	Data        *string           `json:"data"`
	ContentType *string           `json:"contentType"`
	StoredBytes int               `json:"storedBytes"`
	TotalBytes  *int              `json:"totalBytes"`
}

// Message 是一侧已选投影的合并容器；未选择的子字段必须省略。
type Message struct {
	Headers *Headers `json:"headers,omitempty"`
	Body    *Body    `json:"body,omitempty"`
}

// RuleList 是 matchedRules 投影的切片类型。
//
// 用独立类型是为了让 Selected 能用指针区分“未选择 rules”（省略键）和“选择了 rules 但没有
// 命中”（输出空数组）。
type RuleList []capture.MatchedRule

// Selected 是 traffic item 的公开投影形状。
//
// 字段声明顺序即 JSON 键顺序；未选择的键必须为 nil 并被 omitempty 省略。
type Selected struct {
	Summary      *Summary  `json:"summary,omitempty"`
	URL          *URL      `json:"url,omitempty"`
	Timing       *Timing   `json:"timing,omitempty"`
	Request      *Message  `json:"request,omitempty"`
	Response     *Message  `json:"response,omitempty"`
	MatchedRules *RuleList `json:"matchedRules,omitempty"`
}

// Project 只投影调用方明确选择的字段。
//
// response 尚不存在时，显式选择的 response headers/body 仍返回 unavailable 事实，而不是省略
// 用户明确要求的字段。函数不读取未选择的 capture 部分，详情查询因此不会因为投影以外的损坏
// 字段失败。
func Project(c capture.Capture, selection []Field) Selected {
	var selected Selected
	for _, field := range selection {
		switch field {
		case FieldSummary:
			selected.Summary = projectSummary(c)
		case FieldURL:
			selected.URL = &URL{URL: c.URL, Domain: c.Domain}
		case FieldTiming:
			selected.Timing = projectTiming(c)
		case FieldReqHeaders:
			selected.Request = ensureMessage(selected.Request)
			headers := ProjectHeaders(c.Request)
			selected.Request.Headers = &headers
		case FieldReqBody:
			selected.Request = ensureMessage(selected.Request)
			body := ProjectMessageBody(c.Request)
			selected.Request.Body = &body
		case FieldResHeaders:
			selected.Response = ensureMessage(selected.Response)
			headers := UnavailableHeaders()
			if c.Response != nil {
				headers = ProjectHeaders(*c.Response)
			}
			selected.Response.Headers = &headers
		case FieldResBody:
			selected.Response = ensureMessage(selected.Response)
			body := UnavailableBody()
			if c.Response != nil {
				body = ProjectMessageBody(*c.Response)
			}
			selected.Response.Body = &body
		case FieldRules:
			rules := make(RuleList, 0, len(c.MatchedRules))
			rules = append(rules, c.MatchedRules...)
			selected.MatchedRules = &rules
		}
	}
	return selected
}

func ensureMessage(message *Message) *Message {
	if message == nil {
		return &Message{}
	}
	return message
}

func projectSummary(c capture.Capture) *Summary {
	return &Summary{
		Method:     c.Method,
		URL:        c.URL,
		Status:     c.Status,
		ClientIP:   c.ClientIP,
		StartedAt:  c.StartedAt,
		EndedAt:    c.EndedAt,
		DurationMs: durationMs(c.StartedAt, c.EndedAt),
	}
}

func projectTiming(c capture.Capture) *Timing {
	phases := make([]capture.TimingEntry, 0, len(c.Timing))
	phases = append(phases, c.Timing...)
	return &Timing{
		StartedAt:  c.StartedAt,
		EndedAt:    c.EndedAt,
		DurationMs: durationMs(c.StartedAt, c.EndedAt),
		Phases:     phases,
	}
}

// durationMs 只在两个时间戳都合法且结束时 >= 开始时给出差值。
//
// 时间戳本身是 capture 事实，不能为了给出 duration 而修正或交换它们。
func durationMs(startedAt string, endedAt *string) *int64 {
	if endedAt == nil {
		return nil
	}
	start, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return nil
	}
	end, err := time.Parse(time.RFC3339Nano, *endedAt)
	if err != nil || end.Before(start) {
		return nil
	}
	value := end.Sub(start).Milliseconds()
	return &value
}

// ProjectHeaders 投影一侧 headers 与 trailers。
func ProjectHeaders(message capture.Message) Headers {
	return Headers{
		Headers:  ProjectHeaderBlock(message.Headers),
		Trailers: ProjectHeaderBlock(message.Trailers),
	}
}

// ProjectHeaderBlock 投影一个 header/trailer 块。
func ProjectHeaderBlock(block capture.HeaderBlock) HeaderBlock {
	entries := make([]capture.HeaderEntry, 0, len(block.Entries))
	entries = append(entries, block.Entries...)
	return HeaderBlock{State: block.State, Entries: entries, Truncated: block.Truncated}
}

// UnavailableHeaders 构造“该侧 headers 不可用”的投影。
func UnavailableHeaders() Headers {
	empty := HeaderBlock{State: capture.HeaderUnavailable, Entries: []capture.HeaderEntry{}, Truncated: false}
	return Headers{Headers: empty, Trailers: empty}
}

// ProjectMessageBody 投影一侧正文。
func ProjectMessageBody(message capture.Message) Body {
	return ProjectBody(message.Body, message.ContentType)
}

// UnavailableBody 构造“该侧正文不可用”的投影。
func UnavailableBody() Body {
	return Body{State: capture.BodyUnavailable, StoredBytes: 0}
}

// ProjectBody 把规范化正文投影成公开编码视图。
//
// 判据是已存字节整体是否通过 UTF-8 校验，与是否截断无关；text 数据逐字节忠实于已存字节
// （保留开头 BOM），因此 data 重新编码得到的字节数恒等于 storedBytes。
func ProjectBody(body capture.Body, contentType *string) Body {
	projected := Body{
		State:       body.State,
		ContentType: contentType,
		StoredBytes: body.StoredBytes,
		TotalBytes:  body.TotalBytes,
	}
	switch body.State {
	case capture.BodyEmpty, capture.BodyAvailable, capture.BodyTruncated:
	default:
		return projected
	}
	if body.Payload == nil {
		// 规范化已保证这三种 state 带 payload；这里防御性地不伪造字节。
		return projected
	}
	if body.Payload.UTF8 {
		encoding := EncodingUTF8
		data := string(body.Payload.Bytes)
		projected.Encoding = &encoding
		projected.Data = &data
		return projected
	}
	encoding := EncodingBase64
	data := encodeBase64(body.Payload.Bytes)
	projected.Encoding = &encoding
	projected.Data = &data
	return projected
}

// String 返回投影字段的连接形式，便于 text 渲染与测试断言。
func (s Selected) String() string {
	parts := make([]string, 0, 6)
	if s.Summary != nil {
		parts = append(parts, string(FieldSummary))
	}
	if s.URL != nil {
		parts = append(parts, string(FieldURL))
	}
	if s.Timing != nil {
		parts = append(parts, string(FieldTiming))
	}
	if s.Request != nil {
		if s.Request.Headers != nil {
			parts = append(parts, string(FieldReqHeaders))
		}
		if s.Request.Body != nil {
			parts = append(parts, string(FieldReqBody))
		}
	}
	if s.Response != nil {
		if s.Response.Headers != nil {
			parts = append(parts, string(FieldResHeaders))
		}
		if s.Response.Body != nil {
			parts = append(parts, string(FieldResBody))
		}
	}
	if s.MatchedRules != nil {
		parts = append(parts, string(FieldRules))
	}
	return strings.Join(parts, ",")
}
