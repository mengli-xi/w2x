package getdata

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 参数上限都是适配器自己的防线，不对应 Whistle 的缓存容量语义。
// 超过这些值说明调用方拼错了批次，应在发出请求前失败，而不是让 URL 被上游拒绝。
const (
	// MinDiscoverCount / MaxDiscoverCount 是单页发现允许的 count 范围。
	MinDiscoverCount = 1
	MaxDiscoverCount = 100
	// InitialCursor 是发现游标的初始 sentinel。
	//
	// Whistle 只把它当作“缓存开头”的锚点（契约 §1），不会与真实记录 ID 混淆；调用方不要自己
	// 拼这个字面量，否则 sentinel 与“某个真实 ID 恰好是 0”的语义会悄悄分叉。
	InitialCursor = "0"
	// MaxRefreshIDs 限制单次 ids 批量刷新数量，避免超长 query 被上游/代理拒绝。
	MaxRefreshIDs = 100

	maxIdentifierBytes  = 128
	maxFilterURLBytes   = 4096
	maxHeaderNameBytes  = 256
	maxHeaderValueBytes = 4096
	maxFilterIPBytes    = 256
	maxStatusBytes      = 32
)

// RequestKind 是四类只读查询的闭合集合。
//
// 不提供“任意参数组合”的通用入口：发现必须带游标，刷新与时间探针固定带
// startTime=-1，endId 探针固定 count=0。这样不会因为漏传游标而把最近请求当成新请求。
type RequestKind string

const (
	// KindDiscover 从 cursor 之后发现新请求，可带 Whistle 侧过滤；同一形状还可以额外带
	// composerReqId 核对锚点存在性（见 NewAnchoredDiscoverRequest）。
	KindDiscover RequestKind = "discover"
	// KindRefresh 按已知 ID 刷新记录，可选 status 传已读长度以省正文。
	KindRefresh RequestKind = "refresh"
	// KindEndProbe 只取 endId，不返回任何记录。
	KindEndProbe RequestKind = "end-probe"
	// KindComposerTime 只读取一个已知 ID 的时间字段，不带正文。
	KindComposerTime RequestKind = "composer-time"
)

// Filter 是下推给 Whistle 的过滤条件子集。
//
// 三个字段对应 Whistle 的 url、请求头 name/value、ip 参数。适配器只负责原样传递：
// URL 由 Whistle 用小写子串匹配；请求头 name/value 也都是小写子串匹配；ip 在 2.10.9
// 对单个字面 IP 并不生效（见 contracts/whistle-2.10.9-get-data.md），调用方仍需在
// Go 侧完整求值过滤，不能把这里当成最终判定。
type Filter struct {
	URL         string
	HeaderName  string
	HeaderValue string
	IP          string
}

// Request 是已经通过构造期校验的 get-data 查询。
//
// 字段不导出，外部只能通过 New*Request 构造，避免绕过“发现必须有游标”和
// “composerReqId 必须配 startTime=-1”这两个安全前提。
type Request struct {
	kind     RequestKind
	cursor   string
	count    int
	filter   *Filter
	ids      []string
	statuses []string
	// composerID 是同名的上游参数：KindComposerTime 的时间探针目标，或 KindDiscover 的
	// 锚点核对 ID。空串表示本次请求不带 composerReqId。
	composerID string
}

// Kind 返回请求类别。
func (r Request) Kind() RequestKind { return r.kind }

// Count 返回本次查询请求的 count；只有发现请求会带非零值。
//
// 它是“这一次实际请求的页大小”，可能小于配置页大小（调用方按上一页响应估算后调小），也可能大于
// Response.PageSize（适配器因响应过大减半重试过）。调用方核对页大小时必须用这个值对账，而不是拿配置值。
func (r Request) Count() int { return r.count }

// Cursor 返回本次查询的 startTime 游标（发现页的续读锚点，刷新与时间探针固定为特殊值）。
//
// 游标是 opaque 字符串，调用方只能做相等比较，不能按数字或字典序解释；这里暴露它只为让调用方与
// 测试能确认“续读用的是哪一页的锚点”，不会绕过构造期校验。
func (r Request) Cursor() string { return r.cursor }

// Anchor 返回发现请求同时核对的锚点 ID；空串表示本次请求不核对锚点。
//
// 锚点存在性只能从响应里的 data.composerTime 判断（契约 §15.1），不能由 newIds 是否为空推断；
// 这个访问器只让调用方/测试确认“这一页是否带上了核对”，不改变请求形状。
func (r Request) Anchor() string {
	if r.kind != KindDiscover {
		return ""
	}
	return r.composerID
}

// withCount 返回换成本次页大小的副本，供“响应过大时按页大小减半重试”使用。
//
// 只改 count，其余参数（游标、过滤条件、锚点核对、固定 startTime）保持不变：重试必须读同一个
// 窗口，否则返回的记录会来自另一个位置，锚点核对也会指向另一个页面。
func (r Request) withCount(count int) Request {
	r.count = count
	return r
}

// NewDiscoverRequest 构造发现请求。
//
// cursor 是 opaque 字符串（初始值为 "0"），适配器不按数字或字典序解释它；
// count 限制在 1..100。filter 为 nil 时不向 Whistle 下推任何条件。
func NewDiscoverRequest(cursor string, count int, filter *Filter) (Request, error) {
	return newDiscoverRequest(cursor, count, filter, "")
}

// NewAnchoredDiscoverRequest 构造“发现 + 锚点存在性核对”请求。
//
// 请求形状与 NewDiscoverRequest 相同，额外带 composerReqId=<anchor>：Whistle 的 newIds 扫描与
// composerReqId 的精确查找是两条独立路径（契约 §15.1、C1），所以一次请求就能同时拿到“cursor
// 之后有哪些新记录”和“这个锚点是否仍在缓存”。锚点存在性只能看响应里的 data.composerTime，
// newIds 为空不能证明锚点还在，锚点缺失也不能证明没有新记录。
//
// cursor 为 InitialCursor 时拒绝带锚点：初始哨兵不对应任何真实记录，带上它只会被上游当成未知
// ID，把“还没建立锚点”误判成“锚点已被淘汰”。需要核对锚点时 cursor 必须已经是真实 ID。
func NewAnchoredDiscoverRequest(cursor string, count int, filter *Filter, anchor string) (Request, error) {
	if anchor == "" {
		// 空锚点等于“不核对”；不静默降级成普通发现，避免调用方以为核对过。
		return Request{}, newError(ReasonRequestInvalid, "$.anchor")
	}
	return newDiscoverRequest(cursor, count, filter, anchor)
}

// newDiscoverRequest 是两种发现请求的共同实现。
//
// anchor 非空时进入“发现 + 锚点核对”形态；两条路径共用游标、count 与过滤校验，避免两种
// 构造入口对同一组参数给出不同结论。
func newDiscoverRequest(cursor string, count int, filter *Filter, anchor string) (Request, error) {
	if err := validateOpaqueIdentifier(cursor, "$.cursor"); err != nil {
		return Request{}, err
	}
	if count < MinDiscoverCount || count > MaxDiscoverCount {
		return Request{}, newError(ReasonRequestInvalid, "$.count")
	}
	var copied *Filter
	if filter != nil {
		f, err := validateFilter(*filter)
		if err != nil {
			return Request{}, err
		}
		copied = &f
	}
	if anchor != "" {
		if err := validateAnchor(cursor, anchor); err != nil {
			return Request{}, err
		}
	}
	return Request{kind: KindDiscover, cursor: cursor, count: count, filter: copied, composerID: anchor}, nil
}

// NewRefreshRequest 构造已知 ID 的刷新请求。
//
// ids 顺序即响应中 ids 回显顺序；statuses 为 nil 时不发送 status，记录保持完整。
// 提供 statuses 时必须与 ids 等长，每项形如 "<reqLen>-<resLen>"：空段表示该侧按
// Whistle 规则删除正文/headers，数字段表示该侧已读的 base64 前缀长度。
func NewRefreshRequest(ids []string, statuses []string) (Request, error) {
	if len(ids) == 0 || len(ids) > MaxRefreshIDs {
		return Request{}, newError(ReasonRequestInvalid, "$.ids")
	}
	seen := make(map[string]struct{}, len(ids))
	copiedIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := validateOpaqueIdentifier(id, "$.ids"); err != nil {
			return Request{}, err
		}
		// 逗号是上游 ids 参数的分隔符，单个 ID 含逗号会被拆成两个不存在的 ID。
		if strings.Contains(id, ",") {
			return Request{}, newError(ReasonRequestInvalid, "$.ids")
		}
		if _, ok := seen[id]; ok {
			return Request{}, newError(ReasonRequestInvalid, "$.ids")
		}
		seen[id] = struct{}{}
		copiedIDs = append(copiedIDs, id)
	}
	var copiedStatuses []string
	if statuses != nil {
		if len(statuses) != len(ids) {
			return Request{}, newError(ReasonRequestInvalid, "$.status")
		}
		copiedStatuses = make([]string, 0, len(statuses))
		for _, status := range statuses {
			if !validStatus(status) {
				return Request{}, newError(ReasonRequestInvalid, "$.status")
			}
			copiedStatuses = append(copiedStatuses, status)
		}
	}
	return Request{kind: KindRefresh, cursor: "-1", ids: copiedIDs, statuses: copiedStatuses}, nil
}

// NewEndProbeRequest 构造只读 endId 的探针请求（count=0）。
//
// count=0 时 Whistle 不返回条目，只带 endId；适配器仍显式发送 startTime=0，
// 保证请求形状固定，不依赖“缺省等于最近”的上游行为。
func NewEndProbeRequest() Request {
	return Request{kind: KindEndProbe, cursor: InitialCursor}
}

// NewComposerTimeRequest 构造单个已知 ID 的时间探针。
//
// 该请求固定使用 startTime=-1；仅传 composerReqId 会让 Whistle 顺带返回最近请求
// 及完整正文，因此不存在省略 startTime=-1 的构造路径。
func NewComposerTimeRequest(id string) (Request, error) {
	if err := validateOpaqueIdentifier(id, "$.composerReqId"); err != nil {
		return Request{}, err
	}
	if strings.Contains(id, ",") {
		return Request{}, newError(ReasonRequestInvalid, "$.composerReqId")
	}
	return Request{kind: KindComposerTime, cursor: "-1", composerID: id}, nil
}

// validate 在发送 HTTP 请求前复核不变量。
//
// 构造函数已经校验过一次；这里仍检查零值 Request，避免 Do 收到结构体字面量时
// 发出一个没有 startTime 的默认查询。
func (r Request) validate() *Error {
	switch r.kind {
	case KindDiscover:
		if err := validateOpaqueIdentifier(r.cursor, "$.cursor"); err != nil {
			return err
		}
		if r.count < MinDiscoverCount || r.count > MaxDiscoverCount {
			return newError(ReasonRequestInvalid, "$.count")
		}
		if r.filter != nil {
			if _, err := validateFilter(*r.filter); err != nil {
				return err
			}
		}
		// 发现不能与 ids+status 混用（契约 §15.2、C2）：同一 ID 的完整版本会被 status 版本
		// 覆盖，响应里没有任何字段能区分，调用方会拿部分记录当完整记录。构造入口不提供该
		// 组合，这里再拒绝结构体字面量。
		if len(r.ids) != 0 || len(r.statuses) != 0 {
			return newError(ReasonRequestInvalid, "$")
		}
		if r.composerID != "" {
			return validateAnchor(r.cursor, r.composerID)
		}
		return nil
	case KindRefresh:
		if r.cursor != "-1" || r.count != 0 || r.filter != nil || r.composerID != "" {
			return newError(ReasonRequestInvalid, "$")
		}
		if len(r.ids) == 0 || len(r.ids) > MaxRefreshIDs || (len(r.statuses) != 0 && len(r.statuses) != len(r.ids)) {
			return newError(ReasonRequestInvalid, "$.ids")
		}
		for _, status := range r.statuses {
			if !validStatus(status) {
				return newError(ReasonRequestInvalid, "$.status")
			}
		}
		return nil
	case KindEndProbe:
		if r.cursor != InitialCursor || r.count != 0 || r.filter != nil || len(r.ids) != 0 || len(r.statuses) != 0 || r.composerID != "" {
			return newError(ReasonRequestInvalid, "$")
		}
		return nil
	case KindComposerTime:
		// composerReqId 必须与 startTime=-1 同时出现；这是构造安全前提的运行时复核。
		if r.cursor != "-1" || r.composerID == "" || r.count != 0 || r.filter != nil || len(r.ids) != 0 || len(r.statuses) != 0 {
			return newError(ReasonRequestInvalid, "$.composerReqId")
		}
		return nil
	default:
		return newError(ReasonRequestInvalid, "$")
	}
}

// query 把已校验请求翻译成 Whistle 的 query 参数。
func (r Request) query() url.Values {
	params := url.Values{}
	params.Set("startTime", r.cursor)
	// -3 让 Whistle 跳过服务端日志（biz/webui/cgi-bin/get-data.js 的 stopRecordSvrLog）：
	// 适配器只要流量，每页捎带 svrLog 会白白放大响应体积并挤占字节上限。
	params.Set("startSvrLogTime", "-3")
	switch r.kind {
	case KindDiscover:
		params.Set("count", strconv.Itoa(r.count))
		if r.filter != nil {
			if r.filter.URL != "" {
				params.Set("url", r.filter.URL)
			}
			if r.filter.HeaderName != "" {
				params.Set("name", r.filter.HeaderName)
				if r.filter.HeaderValue != "" {
					params.Set("value", r.filter.HeaderValue)
				}
			}
			if r.filter.IP != "" {
				params.Set("ip", r.filter.IP)
			}
		}
		if r.composerID != "" {
			// 与发现同请求：上游对 composerReqId 做 reqData 精确查找，和 newIds 的扫描互不影响
			// （契约 §15.1），所以锚点存在性不需要另一次请求。
			params.Set("composerReqId", r.composerID)
		}
	case KindRefresh:
		params.Set("ids", strings.Join(r.ids, ","))
		if r.statuses != nil {
			params.Set("status", strings.Join(r.statuses, ","))
		}
	case KindEndProbe:
		params.Set("count", "0")
	case KindComposerTime:
		params.Set("composerReqId", r.composerID)
	}
	return params
}

// validateAnchor 复核“发现 + 锚点核对”的组合约束。
//
// 锚点必须是可用的上游 ID 形状，且不能与 ids 参数的分隔符冲突；cursor 为 InitialCursor 时
// 没有真实锚点可核对（见 NewAnchoredDiscoverRequest）。这两条都在发出请求前失败，避免把
// “还没建立锚点”变成一次假的“锚点已淘汰”判断。
func validateAnchor(cursor, anchor string) *Error {
	if !identifierValid(anchor) || strings.Contains(anchor, ",") {
		return newError(ReasonRequestInvalid, "$.anchor")
	}
	if cursor == InitialCursor {
		return newError(ReasonRequestInvalid, "$.anchor")
	}
	return nil
}

// validateFilter 校验下推条件的基本形状，不做语义匹配。
func validateFilter(filter Filter) (Filter, *Error) {
	if filter.HeaderValue != "" && filter.HeaderName == "" {
		return Filter{}, newError(ReasonRequestInvalid, "$.filter.name")
	}
	if len(filter.URL) > maxFilterURLBytes {
		return Filter{}, newError(ReasonRequestInvalid, "$.filter.url")
	}
	if filter.HeaderName != "" && len(filter.HeaderName) > maxHeaderNameBytes {
		return Filter{}, newError(ReasonRequestInvalid, "$.filter.name")
	}
	if len(filter.HeaderValue) > maxHeaderValueBytes {
		return Filter{}, newError(ReasonRequestInvalid, "$.filter.value")
	}
	if len(filter.IP) > maxFilterIPBytes {
		return Filter{}, newError(ReasonRequestInvalid, "$.filter.ip")
	}
	for _, field := range []struct {
		path  string
		value string
	}{
		{path: "$.filter.url", value: filter.URL},
		{path: "$.filter.name", value: filter.HeaderName},
		{path: "$.filter.value", value: filter.HeaderValue},
		{path: "$.filter.ip", value: filter.IP},
	} {
		if !validText(field.value) {
			return Filter{}, newError(ReasonRequestInvalid, field.path)
		}
	}
	return filter, nil
}

// identifierValid 只判断“可用作上游 ID/游标”的形状。
//
// 它不解释 ID 的组成，也不比较大小；以 '-' 开头的值被拒绝，因为 -1/-2 是 Whistle
// 的特殊 startTime 语义，误传会静默改变响应形状。
func identifierValid(value string) bool {
	if value == "" || len(value) > maxIdentifierBytes || value[0] == '-' {
		return false
	}
	return validText(value)
}

// validateOpaqueIdentifier 把 ID/游标形状错误映射成调用方参数错误。
func validateOpaqueIdentifier(value, path string) *Error {
	if !identifierValid(value) {
		return newError(ReasonRequestInvalid, path)
	}
	return nil
}

// validText 拒绝非法 UTF-8 与控制字符；query 参数里出现它们通常意味着调用方把
// 二进制正文或错误字段当成了 ID。
func validText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// validStatus 校验 "<reqLen>-<resLen>" 形状；两段都可以为空，数字必须能放进 int64。
var statusPattern = regexp.MustCompile(`^([0-9]*)-([0-9]*)$`)

func validStatus(status string) bool {
	if len(status) > maxStatusBytes {
		return false
	}
	match := statusPattern.FindStringSubmatch(status)
	if match == nil {
		return false
	}
	for _, part := range match[1:] {
		if part == "" {
			continue
		}
		if _, err := strconv.ParseInt(part, 10, 64); err != nil {
			return false
		}
	}
	return true
}
