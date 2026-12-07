package getdata

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strconv"
)

// FieldKind 是一个 Whistle JSON 字段的观测类型。
type FieldKind uint8

const (
	// FieldMissing 表示 Whistle 没有提供这个键。
	FieldMissing FieldKind = iota
	// FieldNull 表示键存在且值为 null。
	FieldNull
	// FieldString 表示字符串。
	FieldString
	// FieldNumber 表示 JSON 数字。
	FieldNumber
	// FieldBool 表示布尔值。
	FieldBool
	// FieldOther 表示键存在但不是标量（对象、数组）。
	FieldOther
)

// Field 是一个 Whistle JSON 字段的原始观测事实。
//
// 适配器不再判断单个字段“能不能用”：字段缺失、null、类型不符和中断 sentinel（
// res.statusCode 的 "aborted"/"captureError"）都原样保留，由规范化层决定降级方式并记
// metadata issue。因此必须区分六种事实，不能用 Go 零值表达缺失；零值等于 FieldMissing。
type Field struct {
	kind   FieldKind
	text   string
	number float64
	flag   bool
}

// StringField 构造字符串事实。
func StringField(value string) Field { return Field{kind: FieldString, text: value} }

// NumberField 构造数字事实。
func NumberField(value float64) Field { return Field{kind: FieldNumber, number: value} }

// BoolField 构造布尔事实。
func BoolField(value bool) Field { return Field{kind: FieldBool, flag: value} }

// NullField 构造“键存在且值为 null”的事实。
func NullField() Field { return Field{kind: FieldNull} }

// OtherField 构造“键存在但不是标量”的事实。
func OtherField() Field { return Field{kind: FieldOther} }

// Kind 返回观测类型。
func (f Field) Kind() FieldKind { return f.kind }

// Present 表示该键在 JSON 中出现过（值可能是 null 或类型不符）。
func (f Field) Present() bool { return f.kind != FieldMissing }

// Text 返回字符串值；不是字符串时 ok 为 false。
func (f Field) Text() (string, bool) {
	if f.kind != FieldString {
		return "", false
	}
	return f.text, true
}

// Number 返回数字值；不是数字时 ok 为 false。
//
// 超出 float64 范围的 JSON 数字（例如 1e999）保留成正负无穷：规范化层会把它判成
// invalid-value，比在这里伪装成 invalid-type 更准确。
func (f Field) Number() (float64, bool) {
	if f.kind != FieldNumber {
		return 0, false
	}
	return f.number, true
}

// Boolean 返回布尔值；不是布尔时 ok 为 false。
func (f Field) Boolean() (bool, bool) {
	if f.kind != FieldBool {
		return false, false
	}
	return f.flag, true
}

// HeaderField 是 headers/trailers 对象里的一个观察条目。
//
// 一个名字下的多个值必须分别成条，顺序与 Whistle JSON 中的成员顺序一致；规范化按这个顺序
// 保留“完整条目前缀”，所以适配器不能把它合并或去重。
type HeaderField struct {
	// Name 是 Whistle 记录的 header 名原始拼写。
	Name string
	// Values 是一个或多个值。
	Values []string
	// Invalid 表示该条目的值不是 string 或 string 数组（规范化按截断处理）。
	Invalid bool
}

// HeaderBlock 是一侧 headers 或 trailers 的原始观察。
//
// Present 为 false 表示 Whistle 没提供该键，或提供的不是对象：两种事实都无法还原出一条
// header，规范化层按“缺失”处理，因此适配器不再区分（否则每条记录都要多一个错误通道）。
type HeaderBlock struct {
	// Present 为 true 时 Fields 是完整观察。
	Present bool
	// Fields 保留 Whistle JSON 中的观察顺序。
	Fields []HeaderField
	// RawNames 把 header 名映射到观察到的原始大小写；只收录字符串值。
	RawNames map[string]string
}

// Body 是单侧正文事实。
//
// Base64 保持上游原样，不在适配器里解码或做 UTF-8 规范化。PreLen 是 Whistle 的“已读
// base64 前缀字符数”：有值时 Base64 只是后缀，调用方必须用它自己保存的前 PreLen 个
// base64 字符拼接，不能当成字节偏移。谁都没有时按 Field.kind 区分“键缺失”和
// “值是 false/null/其他类型”，这是判断正文被整段丢弃的唯一依据之一。
type Body struct {
	// Text 是 Whistle 的 body 字段：空串、合成文本（aborted/解压错误栈）或 false。
	Text Field
	// Base64 是 get-data 读出的 canonical base64；缺失表示当前没有保留该正文。
	Base64 Field
	// PreLen 只在该侧正文被按已读长度截断（status 刷新）时出现。
	PreLen Field
	// Size 是 Whistle 统计的传输字节数（req.size/res.size）。
	Size Field
	// UnzipSize 是解压后的字节数，Whistle 只在它不等于 Size 时记录。
	UnzipSize Field
}

// BodyState 是单侧正文的观察形态。
//
// 它只是把 Body 的字段事实压成调用方必须区分的几档，不解码、也不判断正文能否用于过滤：
// “还没有正文事实”与“body 是空串（被 status 刷新删掉）”必须分开，否则观察层会把不可用正文
// 当成空正文（契约 §15.3）。
type BodyState uint8

const (
	// BodyNotObserved 表示这一侧既没有 body 键也没有 base64：正文事实还没写入（在途），
	// 或该侧结构上没有正文。不能用它推断“正文为空”。
	BodyNotObserved BodyState = iota
	// BodyCaptured 表示上游给了 base64；PreLen 存在时它只是后缀，不是完整正文。
	BodyCaptured
	// BodyStripped 表示 body 是空串且没有 base64：正文已被上游按 status 规则删除
	// （removeBase64），当前不可用，**不是空正文**（契约 §15.3、lib/util/data-server.js:283-310）。
	BodyStripped
	// BodyDropped 表示 body 显式为 false：Whistle 声明没有捕获到正文（本来就没有，或整段
	// 丢弃）；两者要靠 Size 区分（契约 §10）。
	BodyDropped
	// BodyInterrupted 表示 body 是中断占位符 "aborted"。
	BodyInterrupted
	// BodySyntheticText 表示 body 是非空文本（解压错误栈等合成文本），不是捕获到的字节正文。
	BodySyntheticText
	// BodyOther 表示其他形状（null、数字、非字符串 base64 等），调用方只能按未知处理。
	BodyOther
)

// State 把这一侧的字段事实归类成观察形态。
//
// 判定顺序与 Whistle 的写入顺序一致：先看 base64（有字节），再看 body 文本（合成文本/中断），
// 最后看 false/缺失。`body:""` 且没有 base64 只会在 base64 被删除后出现，因此归为
// BodyStripped，而不是“空正文”；真正的零长正文是 base64 存在且为空串，归 BodyCaptured。
func (b Body) State() BodyState {
	if b.Base64.Present() {
		if _, ok := b.Base64.Text(); !ok {
			return BodyOther
		}
		return BodyCaptured
	}
	if text, ok := b.Text.Text(); ok {
		switch text {
		case "":
			return BodyStripped
		case "aborted":
			return BodyInterrupted
		default:
			return BodySyntheticText
		}
	}
	if dropped, ok := b.Text.Boolean(); ok {
		if !dropped {
			return BodyDropped
		}
		return BodyOther
	}
	if !b.Text.Present() {
		return BodyNotObserved
	}
	return BodyOther
}

// RequestSide 是记录的请求侧。
//
// Method/IP/HTTPVersion 都是事实而不是校验结果：缺失或类型不符由规范化层记 metadata
// issue，不能因为一条可疑字段让整页失败。
type RequestSide struct {
	Method      Field
	IP          Field
	HTTPVersion Field
	Headers     HeaderBlock
	Trailers    HeaderBlock
	Body        Body
}

// ResponseSide 是记录的响应侧。
//
// StatusCode 可能是数字、数字字符串（replaceStatus 规则）、"aborted"、"aborted (NNN)"
// 或 "captureError"；适配器原样保留，由规范化层判定。
type ResponseSide struct {
	StatusCode Field
	Headers    HeaderBlock
	Trailers   HeaderBlock
	Body       Body
}

// RuleEntry 是 Whistle `rules` 里的一条命中条目。
type RuleEntry struct {
	// Invalid 表示该条目不是对象（规范化时丢弃并记 rules-truncated）。
	Invalid    bool
	File       Field
	RawPattern Field
	Raw        Field
}

// RuleGroup 是一个 operator 及其命中条目。
//
// Whistle 的 operator 可能携带 list：非空 list 已经按观察顺序代表该 operator 的全部命中项，
// 此时顶层条目不能重复计入；list 缺失、为空或不是数组才回退到顶层条目。
type RuleGroup struct {
	Operator string
	Top      RuleEntry
	List     []RuleEntry
}

// Rules 是 Whistle `rules` 字段的观察。
//
// Present 为 false 表示 Whistle 没有提供 rules（或不是对象）：规范化据此记 rules-missing，
// 不能当成“没有命中规则”。Groups 保留 JSON 成员顺序，命中规则输出依赖它。
type Rules struct {
	Present bool
	Groups  []RuleGroup
}

// Record 是 get-data 返回的单条记录。
//
// 字段只表达 Whistle 说了什么：类型不符、null、缺失都原样保留，由
// `internal/traffic/whistlesource` 映射后交给规范化层判定。时间字段
// 全部是上游毫秒时间戳，适配器不做排序或推断。
//
// ReqError/ResError/CaptureError 只反映 Whistle 的显式错误标志：中断记录的 statusCode
// 仍是真实状态码，唯一信号是 reqError 与 body="aborted"，不能靠状态码判断中断。
type Record struct {
	ID        string
	URL       Field
	StartTime Field
	EndTime   Field
	// IsHTTPS 只在 CONNECT/隧道记录上出现；已解密的内层 HTTPS 请求没有这个字段。
	IsHTTPS      bool
	DNSTime      Field
	HTTPSTime    Field
	RequestTime  Field
	ResponseTime Field
	TTFB         Field
	// ErrMsg 是 Whistle 的错误描述；类型不符时保留原事实。
	ErrMsg       Field
	ReqError     bool
	ResError     bool
	CaptureError bool
	// FromComposer 是 Whistle 的 fc 标记（Whistle 写数字 1），表示记录来自 composer。
	FromComposer bool
	// Req 为 nil 表示 Whistle 没有给出可用请求对象（缺失、null 或不是对象）。
	Req *RequestSide
	// Res 为 nil 表示 Whistle 没有给出可用响应对象。
	Res   *ResponseSide
	Rules Rules
}

// ComposerTime 是 composerReqId 探针返回的时间字段。
//
// Whistle 不回传 ID，也不返回 status、错误标志或正文；调用方必须自行绑定到已知目标。
type ComposerTime struct {
	StartTime    int64
	DNSTime      *int64
	RequestTime  *int64
	ResponseTime *int64
	EndTime      *int64
}

// AnchorCheck 是“发现 + 锚点核对”同请求的结果。
//
// 依据契约 §15.1（C1）：锚点存在性只能由 data.composerTime 是否出现判断。Present=false
// 表示该 ID 已不在 Whistle 当前缓存里（被清理，或上游静默回退的未知 ID），既不能推断
// “之后没有新请求”，也不能推断中间没有漏过记录。
type AnchorCheck struct {
	// ID 是本次核对的锚点 ID；Whistle 不回显它，这里保留请求里的值供调用方对账。
	ID string
	// Present 表示 data.composerTime 出现，即锚点仍在当前缓存里。
	Present bool
	// Time 是锚点的时间字段；Present 为 true 时必定非 nil。
	Time *ComposerTime
}

// ServerIdentity 是 get-data 信封里的源实例身份（biz/webui/cgi-bin/util.js 的 getServerInfo）。
//
// 每轮 get-data 都会带上 server 对象（契约 §15.7），观察层靠它把这一轮响应绑定到具体进程：
// 同一端口、同一 storage 换实例后 pid 会变（契约 §15.9），port/version 可能不变。
//
// 这里刻意宽松：字段缺失或类型不符时为零值，因为 search/detail/replay 不需要身份，不该因为
// 一个展示字段让整页失败。观察层必须自己要求 Known()，缺身份时按源故障处理，不能声称
// “仍是同一个实例”。
type ServerIdentity struct {
	// PID 是 server.pid；缺失、类型不符或不是正整数时为 0。
	PID int
	// Port 是 server.port；缺失、类型不符或不是正整数时为 0。
	Port int
	// Version 是信封顶层 version（缺失时回退 server.version）；未知时为空串。
	Version string
}

// Known 表示这份身份足以绑定一个运行实例（即拿到了正整数 PID）。
//
// 用指针接收者，缺身份（nil）时也能安全调用。
func (s *ServerIdentity) Known() bool {
	return s != nil && s.PID > 0
}

// Response 是一次 get-data 查询的严格解析结果。
//
// 缺失字段用 nil 表达：LastID 为 nil 表示没有可推进锚点，EndID 为 nil 表示空缓存，
// ComposerTime 为 nil 表示目标不存在。Records 只包含上游实际返回的记录。
type Response struct {
	Kind              RequestKind
	NewIDs            []string
	RefreshIDs        []string
	Records           map[string]Record
	MissingRefreshIDs []string
	LastID            *string
	EndID             *string
	HasNew            *bool
	ComposerTime      *ComposerTime
	// Anchor 是发现请求同时核对的锚点结果；nil 表示本次请求没有核对锚点。
	//
	// 只有 NewAnchoredDiscoverRequest 构造的发现请求会填它；普通发现永远是 nil，
	// 调用方不能把 nil 当成“锚点已淘汰”。
	Anchor *AnchorCheck
	// StatusRefresh 表示这次刷新带了 status 参数。
	//
	// 此时记录缺 url、rulesHeaders、rules 与该侧 headers/base64 是上游按 status 规则删除的，
	// 不是丢数据（契约 §4、§15.3）；调用方必须把它们当“部分记录”，不能当完整记录使用。
	StatusRefresh bool
	// Server 是源实例身份；信封没有可用的 server 对象时为 nil。
	Server *ServerIdentity
	// PageSize 是本次发现实际使用的 count。
	//
	// 响应超过字节上限时适配器会按页大小减半重试，所以它可能小于调用方请求的 count；
	// 游标推进必须按这个值判断“满页”，否则会把“Whistle 中途停下”误判成“扫到缓存末尾”。
	// 非发现查询固定为 0。
	PageSize int
	// BodyBytes 是本次响应的 JSON 实体字节数（identity 编码，含信封开销）。
	//
	// 它只用于向 summary 报告“本次实际读取了多少字节”（ADR 0018 R25），不参与任何缓存容量
	// 或保留期的推断：Whistle 的响应会被压缩/分块，这个数字不是线上流量体积。响应过大触发
	// 页大小减半时它只是最后一次成功响应的字节数，不含已丢弃的前几次尝试。
	BodyBytes int
}

// recordMode 决定记录里哪些字段必须存在。
//
// 带 status 的刷新会删除 url 与该侧 headers/base64，所以这一模式允许缺失；完整读取出现
// preLen 说明把 status 刷新响应当成了完整记录，正文只是后缀，必须整页失败。
type recordMode int

const (
	recordFull recordMode = iota
	recordStatusRefresh
)

// parseResponse 校验信封并映射成 Response。
//
// 信封（ec/data/newIds/ids/data/lastId/endId/hasNew/composerTime）仍然严格：它们决定调用方
// 能否相信“这一页有哪些记录”。单条记录改为宽松：字段缺失、类型不符、statusCode 是
// Whistle 的中断 sentinel 都原样保留，由规范化层判定并记 metadata issue。
//
// 整个响应体只解一遍（见 decodeDocument）：这棵保留成员顺序的值树就是后续所有形状校验
// 的唯一输入，parse* 函数只取值，不再对任何嵌套值重新开 decoder 或重新扫描。此前逐层
// 解析会让一条 1.4 MB 的 base64 正文被扫描、拷贝近十次，而正文体积正是一页响应的主要开销。
func parseResponse(body []byte, request Request) (*Response, error) {
	document, ok := decodeDocument(body)
	if !ok {
		// 任何位置的 JSON 语法错误（含尾随内容）都与解析位置无关：整页按 $ 失败，
		// 不让一个畸形的深层值伪装成某个具体字段的形状问题。
		return nil, responseInvalid("$")
	}
	top, ok := parseJSONObject(document)
	if !ok {
		return nil, responseInvalid("$")
	}
	ecValue, ok := top.lookup("ec")
	if !ok {
		return nil, responseInvalid("$.ec")
	}
	ec, ok := integerValue(ecValue)
	if !ok || ec != 0 {
		return nil, responseInvalid("$.ec")
	}
	dataValue, ok := top.lookup("data")
	if !ok {
		return nil, responseInvalid("$.data")
	}
	inner, ok := parseJSONObject(dataValue)
	if !ok {
		return nil, responseInvalid("$.data")
	}
	newIDs, err := parseIDArray(inner, "newIds", "$.data.newIds")
	if err != nil {
		return nil, err
	}
	switch request.kind {
	case KindDiscover:
		// 一页命中的 newIds 不可能超过本次请求的 count；超过说明响应与请求不匹配。
		if len(newIDs) > request.count {
			return nil, responseInvalid("$.data.newIds")
		}
	default:
		// 刷新、endId 探针与时间探针都不应该带回“新请求”。
		if len(newIDs) != 0 {
			return nil, responseInvalid("$.data.newIds")
		}
	}
	refreshIDs, err := parseIDArray(inner, "ids", "$.data.ids")
	if err != nil {
		return nil, err
	}
	if !sameStrings(refreshIDs, request.ids) {
		return nil, responseInvalid("$.data.ids")
	}
	recordsValue, ok := inner.lookup("data")
	if !ok {
		return nil, responseInvalid("$.data.data")
	}
	recordsObject, ok := parseJSONObject(recordsValue)
	if !ok {
		return nil, responseInvalid("$.data.data")
	}

	mode := recordFull
	if request.kind == KindRefresh && request.statuses != nil {
		mode = recordStatusRefresh
	}
	allowed := make(map[string]struct{}, len(newIDs)+len(refreshIDs))
	for _, id := range newIDs {
		allowed[id] = struct{}{}
	}
	for _, id := range refreshIDs {
		allowed[id] = struct{}{}
	}
	records := make(map[string]Record, len(recordsObject))
	keys := make([]string, 0, len(recordsObject))
	seenKeys := make(map[string]struct{}, len(recordsObject))
	for _, member := range recordsObject {
		if _, duplicate := seenKeys[member.Name]; duplicate {
			// 记录表里的重复 key 按形状非法处理（契约 §7）：byKey 只留最后一个会让调用方
			// 不知道读到的是哪一条，也不能假装两页记录是同一条。
			return nil, responseInvalid("$.data.data")
		}
		seenKeys[member.Name] = struct{}{}
		keys = append(keys, member.Name)
	}
	// 记录表用 map 对外暴露，解析顺序固定下来，错误路径与结果才可复现。
	sort.Strings(keys)
	byKey := make(map[string]node, len(recordsObject))
	for _, member := range recordsObject {
		byKey[member.Name] = member.Value
	}
	for _, key := range keys {
		if _, ok := allowed[key]; !ok {
			// 上游只返回 newIds 与 ids 里出现过的记录；额外 key 说明形状漂移。
			return nil, responseInvalid("$.data.data")
		}
		record, recordErr := parseRecord(key, byKey[key], mode)
		if recordErr != nil {
			return nil, recordErr
		}
		records[key] = record
	}
	for _, id := range newIDs {
		if _, ok := records[id]; !ok {
			return nil, responseInvalid("$.data.data")
		}
	}
	missing := make([]string, 0, len(refreshIDs))
	for _, id := range refreshIDs {
		if _, ok := records[id]; !ok {
			missing = append(missing, id)
		}
	}

	lastID, err := optionalIdentifier(inner, "lastId", "$.data.lastId")
	if err != nil {
		return nil, err
	}
	endID, err := optionalIdentifier(inner, "endId", "$.data.endId")
	if err != nil {
		return nil, err
	}
	hasNew, err := optionalBool(inner, "hasNew", "$.data.hasNew")
	if err != nil {
		return nil, err
	}

	switch request.kind {
	case KindDiscover:
		// 源码用 lastNewId 填 lastId：有命中时必须等于最后一条命中，没有命中时省略。
		if len(newIDs) > 0 {
			if lastID == nil || *lastID != newIDs[len(newIDs)-1] {
				return nil, responseInvalid("$.data.lastId")
			}
		} else if lastID != nil {
			return nil, responseInvalid("$.data.lastId")
		}
	case KindRefresh, KindComposerTime:
		// startTime=-1 不进入 getIds，lastId 固定省略。
		if lastID != nil {
			return nil, responseInvalid("$.data.lastId")
		}
	case KindEndProbe:
		// count=0 时 lastId 直接复用 endId；空缓存两者一起缺失。
		if (lastID == nil) != (endID == nil) {
			return nil, responseInvalid("$.data.lastId")
		}
		if lastID != nil && *lastID != *endID {
			return nil, responseInvalid("$.data.lastId")
		}
	}

	composerTime, err := parseComposerTime(inner, request)
	if err != nil {
		return nil, err
	}
	if request.kind != KindDiscover && hasNew != nil {
		// 这些查询没有可发现的新请求，出现 hasNew 说明响应形状与请求不一致。
		return nil, responseInvalid("$.data.hasNew")
	}

	var anchor *AnchorCheck
	if request.Anchor() != "" {
		// 锚点存在性只由 composerTime 是否出现表达（契约 §15.1）：不能看 newIds 是否为空，
		// 也不做“缺失即淘汰”的额外推断。
		anchor = &AnchorCheck{ID: request.Anchor(), Present: composerTime != nil, Time: composerTime}
	}

	pageSize := 0
	if request.kind == KindDiscover {
		pageSize = request.count
	}
	return &Response{
		Kind:              request.kind,
		NewIDs:            newIDs,
		RefreshIDs:        refreshIDs,
		Records:           records,
		MissingRefreshIDs: missing,
		LastID:            lastID,
		EndID:             endID,
		HasNew:            hasNew,
		ComposerTime:      composerTime,
		Anchor:            anchor,
		StatusRefresh:     mode == recordStatusRefresh,
		Server:            parseServerIdentity(top),
		PageSize:          pageSize,
		BodyBytes:         len(body),
	}, nil
}

// parseRecord 解析单条记录；path 里的 [id] 是固定占位符，不拼接真实 ID。
//
// 只有“记录不是对象”和“没有与 key 一致的 id”会让整页失败：记录表的 key 与 id 是流量身份，
// 与契约 §7 的“key 与 id 不一致按形状非法”一致；适配器没有单条错误通道，也没有别的字段
// 能表达“这条记录属于哪个 traffic”。其余内容一律宽松：startTime/req/url 缺失或类型不符
// 交给规范化层按单条记录失败或降级。
func parseRecord(id string, value node, mode recordMode) (Record, error) {
	path := "$.data.data[id]"
	object, ok := parseJSONObject(value)
	if !ok {
		return Record{}, responseInvalid(path)
	}
	recordID, ok := mustString(object, "id")
	if !ok || recordID == "" || recordID != id {
		return Record{}, responseInvalid(path + ".id")
	}
	req, err := parseRequestSide(object, path+".req", mode)
	if err != nil {
		return Record{}, err
	}
	res, err := parseResponseSide(object, path+".res", mode)
	if err != nil {
		return Record{}, err
	}
	return Record{
		ID:           recordID,
		URL:          object.field("url"),
		StartTime:    object.field("startTime"),
		EndTime:      object.field("endTime"),
		IsHTTPS:      object.boolFlag("isHttps"),
		DNSTime:      object.field("dnsTime"),
		HTTPSTime:    object.field("httpsTime"),
		RequestTime:  object.field("requestTime"),
		ResponseTime: object.field("responseTime"),
		TTFB:         object.field("ttfb"),
		ErrMsg:       object.field("errMsg"),
		ReqError:     object.boolFlag("reqError"),
		ResError:     object.boolFlag("resError"),
		CaptureError: object.boolFlag("captureError"),
		FromComposer: object.truthyFlag("fc"),
		Req:          req,
		Res:          res,
		Rules:        parseRules(object),
	}, nil
}

// parseRequestSide 解析 req 对象；缺失、null 或不是对象时返回 nil。
//
// method 不再要求存在：它是 metadata，规范化层会把缺失/类型不符记成
// `req.method` 的 issue，不需要适配器代为判定。
func parseRequestSide(object object, path string, mode recordMode) (*RequestSide, error) {
	value, ok := object.lookup("req")
	if !ok {
		return nil, nil
	}
	fields, ok := parseJSONObject(value)
	if !ok {
		return nil, nil
	}
	body, err := parseBody(fields, path, mode)
	if err != nil {
		return nil, err
	}
	return &RequestSide{
		Method:      fields.field("method"),
		IP:          fields.field("ip"),
		HTTPVersion: fields.field("httpVersion"),
		Headers:     parseHeaderBlock(fields, "headers", "rawHeaderNames"),
		Trailers:    parseHeaderBlock(fields, "trailers", "rawTrailerNames"),
		Body:        body,
	}, nil
}

// parseResponseSide 解析 res 对象；缺失、null 或不是对象时返回 nil。
//
// 在途请求的 res 是空对象，隧道记录的 res 只有 statusCode/headers，因此这里不要求任何字段。
func parseResponseSide(object object, path string, mode recordMode) (*ResponseSide, error) {
	value, ok := object.lookup("res")
	if !ok {
		return nil, nil
	}
	fields, ok := parseJSONObject(value)
	if !ok {
		return nil, nil
	}
	body, err := parseBody(fields, path, mode)
	if err != nil {
		return nil, err
	}
	return &ResponseSide{
		StatusCode: fields.field("statusCode"),
		Headers:    parseHeaderBlock(fields, "headers", "rawHeaderNames"),
		Trailers:   parseHeaderBlock(fields, "trailers", "rawTrailerNames"),
		Body:       body,
	}, nil
}

// parseBody 保留单侧正文的全部事实。
//
// preLen 与记录模式绑定：出现 preLen 说明这一侧只是 base64 后缀，完整读取拿到它就意味着
// 响应与请求类别不一致（正文会被当成完整字节），必须整页失败而不是降级。
func parseBody(fields object, path string, mode recordMode) (Body, error) {
	body := Body{
		Text:      fields.field("body"),
		Base64:    fields.field("base64"),
		PreLen:    fields.field("preLen"),
		Size:      fields.field("size"),
		UnzipSize: fields.field("unzipSize"),
	}
	if body.PreLen.Present() && mode == recordFull {
		return Body{}, responseInvalid(path + ".preLen")
	}
	return body, nil
}

// parseHeaderBlock 解析一侧 headers/trailers 及其 rawHeaderNames/rawTrailerNames。
//
// headers 是 JSON 对象，成员顺序就是 Whistle 的观察顺序；这里必须走保留顺序的解析，
// 否则规范化会在截断时挑错条目，也会让同一个 header 的多个值改变相对位置。
func parseHeaderBlock(container object, key, rawNamesKey string) HeaderBlock {
	value, ok := container.lookup(key)
	if !ok {
		return HeaderBlock{}
	}
	members, ok := parseJSONObject(value)
	if !ok {
		return HeaderBlock{}
	}
	block := HeaderBlock{Present: true, Fields: make([]HeaderField, 0, len(members))}
	for _, member := range members {
		values, ok := parseHeaderValues(member.Value)
		if !ok {
			block.Fields = append(block.Fields, HeaderField{Name: member.Name, Invalid: true})
			continue
		}
		block.Fields = append(block.Fields, HeaderField{Name: member.Name, Values: values})
	}
	if rawNamesValue, ok := container.lookup(rawNamesKey); ok {
		block.RawNames = parseRawNames(rawNamesValue)
	}
	return block
}

// parseHeaderValues 接受字符串或字符串数组；Node 对重复 header 使用数组。
func parseHeaderValues(value node) ([]string, bool) {
	field := decodeField(value)
	if text, ok := field.Text(); ok {
		return []string{text}, true
	}
	if field.Kind() != FieldOther {
		return nil, false
	}
	entries, ok := parseJSONArray(value)
	if !ok {
		return nil, false
	}
	values := make([]string, 0, len(entries))
	for _, entry := range entries {
		text, ok := decodeField(entry).Text()
		if !ok {
			return nil, false
		}
		values = append(values, text)
	}
	return values, true
}

// parseRawNames 只收录字符串值。
//
// 非字符串值按缺失处理：规范化会回退到观察拼写，不能让一个异常的原拼写丢掉 header。
func parseRawNames(value node) map[string]string {
	members, ok := parseJSONObject(value)
	if !ok {
		return nil
	}
	names := make(map[string]string, len(members))
	for _, member := range members {
		text, ok := decodeField(member.Value).Text()
		if !ok || text == "" {
			continue
		}
		names[member.Name] = text
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// parseRules 解析 `rules` 对象；缺失或不是对象时 Present=false。
func parseRules(record object) Rules {
	value, ok := record.lookup("rules")
	if !ok {
		return Rules{}
	}
	members, ok := parseJSONObject(value)
	if !ok {
		return Rules{}
	}
	rules := Rules{Present: true, Groups: make([]RuleGroup, 0, len(members))}
	for _, member := range members {
		rules.Groups = append(rules.Groups, parseRuleGroup(member))
	}
	return rules
}

// parseRuleGroup 解析一个 operator；非对象条目按 Invalid 保留观察位置。
func parseRuleGroup(member objectMember) RuleGroup {
	group := RuleGroup{Operator: member.Name}
	fields, ok := parseJSONObject(member.Value)
	if !ok {
		group.Top = RuleEntry{Invalid: true}
		return group
	}
	group.Top = parseRuleEntry(fields)
	listValue, ok := fields.lookup("list")
	if !ok {
		return group
	}
	entries, ok := parseJSONArray(listValue)
	if !ok || len(entries) == 0 {
		// list 缺失、为空或不是数组时，顶层条目才是唯一命中项。
		return group
	}
	group.List = make([]RuleEntry, 0, len(entries))
	for _, entry := range entries {
		listFields, ok := parseJSONObject(entry)
		if !ok {
			group.List = append(group.List, RuleEntry{Invalid: true})
			continue
		}
		group.List = append(group.List, parseRuleEntry(listFields))
	}
	return group
}

// parseRuleEntry 保留规则条目的原始字段事实。
func parseRuleEntry(fields object) RuleEntry {
	return RuleEntry{
		File:       fields.field("file"),
		RawPattern: fields.field("rawPattern"),
		Raw:        fields.field("raw"),
	}
}

// parseComposerTime 解析可选的时间探针对象。
//
// composerTime 属于信封（目标是否存在），因此保持严格：字段缺失表示目标不存在；显式 null、
// 未知键或缺失/非法 startTime 都说明形状不符合 2.10.9 契约，不能当成“目标缺失”。
//
// 出现 composerTime 的请求只有两种：KindComposerTime（目标时间探针）与带锚点的发现请求
// （KindDiscover + composerReqId，契约 §15.1）。其他请求出现它说明响应与请求不匹配。
func parseComposerTime(inner object, request Request) (*ComposerTime, error) {
	value, ok := inner.lookup("composerTime")
	if !ok {
		return nil, nil
	}
	if request.kind != KindComposerTime && request.Anchor() == "" {
		return nil, responseInvalid("$.data.composerTime")
	}
	fields, ok := parseJSONObject(value)
	if !ok {
		return nil, responseInvalid("$.data.composerTime")
	}
	for _, member := range fields {
		switch member.Name {
		case "startTime", "dnsTime", "requestTime", "responseTime", "endTime":
		default:
			return nil, responseInvalid("$.data.composerTime")
		}
	}
	startTime, ok := integerValue(fields.mustNode("startTime"))
	if !ok || startTime <= 0 {
		return nil, responseInvalid("$.data.composerTime.startTime")
	}
	composer := ComposerTime{StartTime: startTime}
	for _, field := range []struct {
		key    string
		target **int64
	}{
		{key: "dnsTime", target: &composer.DNSTime},
		{key: "requestTime", target: &composer.RequestTime},
		{key: "responseTime", target: &composer.ResponseTime},
		{key: "endTime", target: &composer.EndTime},
	} {
		value, valueErr := optionalInt64(fields, field.key, "$.data.composerTime."+field.key)
		if valueErr != nil {
			return nil, valueErr
		}
		*field.target = value
	}
	return &composer, nil
}

// parseServerIdentity 宽松解析信封里的源实例身份。
//
// server 对象与顶层 version 来自 biz/webui/cgi-bin/util.js 的 getServerInfo（契约 §15.7）。
// 它与“这一页有哪些记录”无关，所以不做严格校验：server 缺失或不是对象时返回 nil，字段类型
// 不符时按未知（零值）处理。观察层自己要求 Known()，缺身份就是源故障；历史查询不读这些字段，
// 不该因为它们整页失败。
func parseServerIdentity(top object) *ServerIdentity {
	value, ok := top.lookup("server")
	if !ok {
		return nil
	}
	fields, ok := parseJSONObject(value)
	if !ok {
		return nil
	}
	identity := &ServerIdentity{
		PID:  positiveInt(fields, "pid"),
		Port: positiveInt(fields, "port"),
	}
	// 顶层 version 是 Whistle 版本；server.version 是同一事实的回退来源（契约 §15.7 两者都出现）。
	if version, ok := top.field("version").Text(); ok && version != "" {
		identity.Version = version
	} else if version, ok := fields.field("version").Text(); ok {
		identity.Version = version
	}
	return identity
}

// positiveInt 读取正整数字段；缺失、类型不符、非正数或超出 int32 时返回 0。
//
// 0 表示未知：合法 PID 与端口都不可能是 0，所以调用方无需再区分“缺失”和“非法”。
func positiveInt(fields object, key string) int {
	value, ok := fields.lookup(key)
	if !ok {
		return 0
	}
	number, ok := integerValue(value)
	if !ok || number <= 0 || number > math.MaxInt32 {
		return 0
	}
	return int(number)
}

// parseIDArray 解析必要且必须存在的 ID 数组。
func parseIDArray(fields object, key, path string) ([]string, error) {
	value, ok := fields.lookup(key)
	if !ok {
		return nil, responseInvalid(path)
	}
	entries, ok := parseStringArray(value)
	if !ok {
		return nil, responseInvalid(path)
	}
	if len(entries) > MaxDiscoverCount {
		return nil, responseInvalid(path)
	}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !identifierValid(entry) {
			return nil, responseInvalid(path)
		}
		if _, duplicate := seen[entry]; duplicate {
			return nil, responseInvalid(path)
		}
		seen[entry] = struct{}{}
	}
	return entries, nil
}

// optionalIdentifier 解析可选 ID 字段：缺失为 nil，null/空串/非法形状都报错。
func optionalIdentifier(fields object, key, path string) (*string, error) {
	value, err := optionalString(fields, key, path)
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, nil
	}
	if !identifierValid(*value) {
		return nil, responseInvalid(path)
	}
	return value, nil
}

// node 是值树里的一个 JSON 值节点。
//
// 整页只解析一次：decodeDocument 用同一个 json.Decoder 把响应体读成一棵保留成员顺序的
// 值树，之后所有 parse* 函数都只在这棵树上取值，不再对任何子树重新开 decoder 或重新扫描。
//
// 节点而不是 any/json.RawMessage 是必须的：
//   - 对象成员必须保留 JSON 里的出现顺序。headers/trailers 的条目顺序和 rules 的 operator
//     顺序都是上游的观察事实：规范化按这个顺序保留“完整条目前缀”，也按这个顺序输出
//     matchedRules。map 会丢掉顺序。
//   - 键名必须按 Whistle 原样区分大小写；解码到结构体对字段名大小写不敏感，会把
//     `data.data` 之类的形状漂移静默接受下来。
//   - 记录表 `data.data` 里的重复 key 要按形状非法拒绝（契约 §7），所以成员必须能逐个观察，
//     不能被 map 折叠掉。
//   - 数字保留字面量（json.Number）：时间戳是大整数，不能经过 float64 往返。
//
// kind 的零值是 jsonNull：object.mustNode 在成员缺失时返回它，integerValue 会按“不是数字”
// 处理，与旧实现返回 nil 原始值的效果一致。
type node struct {
	kind jsonKind
	// text 是字符串值；数字字面量放在 number 里。
	text string
	// number 是数字字面量（UseNumber 保证原样保留）。
	number json.Number
	// flag 是布尔值。
	flag bool
	// members 是对象成员，保留 JSON 中的出现顺序。
	members object
	// entries 是数组元素，保留 JSON 中的出现顺序。
	entries []node
}

// jsonKind 是 node 的 JSON 类型标签。
type jsonKind uint8

const (
	// jsonNull 表示 null（也是 node 的零值）。
	jsonNull jsonKind = iota
	// jsonString 表示字符串。
	jsonString
	// jsonNumber 表示数字，字面量保存在 node.number。
	jsonNumber
	// jsonBool 表示布尔值。
	jsonBool
	// jsonObject 表示对象，成员保存在 node.members。
	jsonObject
	// jsonArray 表示数组，元素保存在 node.entries。
	jsonArray
)

// object 是保留成员顺序的已解析 JSON 对象。
//
// 它只承载顺序与重复键事实，查值语义见 lookup；这里不再持有原始字节，值已经是值树里的节点。
type object []objectMember

// objectMember 是一个对象成员及其已解析的值节点。
type objectMember struct {
	Name  string
	Value node
}

// lookup 返回成员的值节点；重复键以最后一次出现为准，与解码到 map 的行为一致。
func (o object) lookup(name string) (node, bool) {
	var value node
	found := false
	for _, member := range o {
		if member.Name == name {
			value = member.Value
			found = true
		}
	}
	return value, found
}

// mustNode 返回成员的值节点；缺失返回零值节点（kind 为 jsonNull），调用方按“不是数字/不是
// 对象”处理。这与旧实现“缺失时返回 nil 原始值”的判定结果一致。
func (o object) mustNode(name string) node {
	value, _ := o.lookup(name)
	return value
}

// field 返回某个成员的事实；缺失返回 FieldMissing。
func (o object) field(name string) Field {
	value, ok := o.lookup(name)
	if !ok {
		return Field{}
	}
	return decodeField(value)
}

// boolFlag 返回某个成员是否显式为布尔 true。
//
// Whistle 只在为真时写这些标志（缺失或取值异常都等于“未声明”），所以这里不接受字符串等
// 其他类型；类型不符不报错，避免单条记录的异常值让整页失败。
func (o object) boolFlag(name string) bool {
	value, ok := o.field(name).Boolean()
	return ok && value
}

// truthyFlag 接受 true 与数字 1 两种真值。
//
// Whistle 的 `fc`（fromComposer）写的是数字 1 而不是布尔 true；其他取值一律按未声明处理，
// 因为“像真”的字符串不应把设备流量误标成 composer 重放。
func (o object) truthyFlag(name string) bool {
	value := o.field(name)
	if flag, ok := value.Boolean(); ok {
		return flag
	}
	if number, ok := value.Number(); ok {
		return number == 1
	}
	return false
}

// parseJSONObject 取一个已解析的对象节点；不是对象时 ok=false。
//
// 它不再解析字节：成员顺序与重复键信息都在 decodeDocument 建立的这棵树上，重复调用只是
// 一次类型判断。
func parseJSONObject(value node) (object, bool) {
	if value.kind != jsonObject {
		return nil, false
	}
	return value.members, true
}

// parseJSONArray 取一个已解析的数组节点；不是数组时 ok=false。
func parseJSONArray(value node) ([]node, bool) {
	if value.kind != jsonArray {
		return nil, false
	}
	return value.entries, true
}

// parseStringArray 取字符串数组；非字符串元素或不是数组都返回 ok=false。
func parseStringArray(value node) ([]string, bool) {
	entries, ok := parseJSONArray(value)
	if !ok {
		return nil, false
	}
	values := make([]string, 0, len(entries))
	for _, entry := range entries {
		text, ok := decodeField(entry).Text()
		if !ok {
			return nil, false
		}
		values = append(values, text)
	}
	return values, true
}

// decodeDocument 用一个 json.Decoder 把整个响应体读成保留成员顺序的值树，并要求之后只有 EOF。
//
// 一遍解析是这里唯一的解析入口：Whistle 的一页响应体积主要由 base64 正文决定，逐层
// `Decode(&json.RawMessage)` 会让同一段正文被反复扫描、拷贝（外层读 key 拷一次，内层再各自
// 新开 decoder 扫一遍），而正文只有一份、只需要解一次。字符串（含大正文）只由
// Decoder.Token 解一次，之后整棵树只传引用，不再拷贝。
//
// UseNumber 保证大整数（时间戳）不经过 float64 往返；拒绝尾随内容避免把 `{}{}` 或 `{}x`
// 这种响应当成合法 JSON——这两条语义与原实现一致，任何语法错误仍然整页失败。
func decodeDocument(body []byte) (node, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	root, err := decodeValue(decoder, 0)
	if err != nil {
		return node{}, false
	}
	var extra json.RawMessage
	if !errors.Is(decoder.Decode(&extra), io.EOF) {
		return node{}, false
	}
	return root, true
}

// maxResponseDepth 是允许的最大容器嵌套层数，把顶层对象/数组算作第 1 层。
//
// 标准库 scanner 的 maxNestingDepth（10000）统计的是未闭合的容器层数，而旧实现对每个
// 成员值都新开 Decoder.Decode，计数从该成员值起算，因此整份响应实际允许 10001 层容器。
// 一遍解析用同一个 decoder 从根读到尾，必须自己守住同一条边界：否则超深响应会从
// “整页 $ 失败”变成“解析成功”，递归建树也失去唯一的深度上限。
const maxResponseDepth = 10001

// decodeValue 从 decoder 读出一个完整 JSON 值并递归构建节点。
//
// depth 是当前值外层已经打开的容器层数（顶层值为 0）：打开新容器时校验层数，标量值本身
// 不占层。任何语法错误、超深嵌套都原样返回错误，由 decodeDocument 统一折成“整页 $ 失败”。
func decodeValue(decoder *json.Decoder, depth int) (node, error) {
	token, err := decoder.Token()
	if err != nil {
		return node{}, err
	}
	switch typed := token.(type) {
	case json.Delim:
		if depth+1 > maxResponseDepth {
			return node{}, errInvalidJSON
		}
		switch typed {
		case '{':
			members := make(object, 0, 8)
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return node{}, err
				}
				name, isString := keyToken.(string)
				if !isString {
					// 对象键必然是字符串：扫描器已经保证了，这里只是不猜一个键名。
					return node{}, errInvalidJSON
				}
				value, err := decodeValue(decoder, depth+1)
				if err != nil {
					return node{}, err
				}
				members = append(members, objectMember{Name: name, Value: value})
			}
			if _, err := decoder.Token(); err != nil {
				return node{}, err
			}
			return node{kind: jsonObject, members: members}, nil
		case '[':
			entries := make([]node, 0, 4)
			for decoder.More() {
				entry, err := decodeValue(decoder, depth+1)
				if err != nil {
					return node{}, err
				}
				entries = append(entries, entry)
			}
			if _, err := decoder.Token(); err != nil {
				return node{}, err
			}
			return node{kind: jsonArray, entries: entries}, nil
		default:
			// 值的起始位置不可能是闭合分隔符；扫描器已经拦住，这里只返回错误。
			return node{}, errInvalidJSON
		}
	case string:
		return node{kind: jsonString, text: typed}, nil
	case json.Number:
		return node{kind: jsonNumber, number: typed}, nil
	case bool:
		return node{kind: jsonBool, flag: typed}, nil
	case nil:
		return node{kind: jsonNull}, nil
	default:
		return node{}, errInvalidJSON
	}
}

// errInvalidJSON 只用于“扫描器不可能产出”的分支，不会作为对外错误码出现。
var errInvalidJSON = errors.New("invalid json value")

// decodeField 把单个已解析值分类成 Field。
//
// 对象与数组归为 FieldOther：适配器只表达“不是标量”，不在这里展开内容。数字保留值本身，
// 超出 float64 范围时 ParseFloat 返回 ±Inf，这个无限值必须保留下来，让规范化层报
// invalid-value，而不是伪装成 invalid-type。
func decodeField(value node) Field {
	switch value.kind {
	case jsonNull:
		return NullField()
	case jsonString:
		return StringField(value.text)
	case jsonNumber:
		number, err := strconv.ParseFloat(value.number.String(), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return OtherField()
		}
		return NumberField(number)
	case jsonBool:
		return BoolField(value.flag)
	default:
		// jsonObject 与 jsonArray：Field 只表达“不是标量”。
		return OtherField()
	}
}

// integerValue 解析整数节点；非数字或带小数都返回 ok=false。
func integerValue(value node) (int64, bool) {
	if value.kind != jsonNumber {
		return 0, false
	}
	parsed, err := value.number.Int64()
	if err != nil {
		return 0, false
	}
	return parsed, true
}

// mustString 读取必要字符串字段；null 不是合法字符串。
func mustString(fields object, key string) (string, bool) {
	value, ok := fields.lookup(key)
	if !ok {
		return "", false
	}
	return decodeField(value).Text()
}

// optionalString 读取可选字符串字段：缺失返回 nil，null 返回错误。
func optionalString(fields object, key, path string) (*string, error) {
	value, ok := fields.lookup(key)
	if !ok {
		return nil, nil
	}
	text, isString := decodeField(value).Text()
	if !isString {
		return nil, responseInvalid(path)
	}
	return &text, nil
}

// optionalInt64 读取可选整数；null 返回错误。
func optionalInt64(fields object, key, path string) (*int64, error) {
	value, ok := fields.lookup(key)
	if !ok {
		return nil, nil
	}
	number, isInt := integerValue(value)
	if !isInt {
		return nil, responseInvalid(path)
	}
	return &number, nil
}

// optionalBool 读取可选布尔；null 返回错误。
func optionalBool(fields object, key, path string) (*bool, error) {
	value, ok := fields.lookup(key)
	if !ok {
		return nil, nil
	}
	flag, isBool := decodeField(value).Boolean()
	if !isBool {
		return nil, responseInvalid(path)
	}
	return &flag, nil
}

// sameStrings 比较 ID 回显；只判断相等，不解释顺序语义。
func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
