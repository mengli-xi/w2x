// Package capture 把一条 Whistle 记录规范化成 w2x 的流量 capture。
//
// 职责边界：本包只接受调用方已经读出的 Whistle 事实（Source），产出 source-neutral 的
// Capture、逐字段完整性和 metadata issues，并给过滤器提供字段读取面；它不读 Whistle、不落盘、
// 不做过滤、不决定输出投影。由于没有任何进程或网络依赖，规范化可以在没有 Whistle 的情况下单测。
//
// 规范化只在“能证明”的范围内下结论：字段缺失、类型不符、取值非法分别记成不同的 metadata
// issue，正文被 Whistle 整段丢弃时不伪造空正文。任何降级都必须留下 completeness reason，
// 否则命令行会把不完整事实当成完整结果输出。
package capture

// State 是一条 capture 的生命周期事实。
//
// 它不复用“是否有响应”“是否记录错误”之类的布尔组合：Whistle 的中断、TLS 失败和仍在进行
// 是三种不同事实，混在一起会让 Agent 无法判断请求是否真的发生过。
type State string

const (
	// StateInFlight 表示请求尚未出现 endTime，仍可能继续变化。
	StateInFlight State = "in-flight"
	// StateComplete 表示已结束且所有需要的事实都完整。
	StateComplete State = "complete"
	// StateAborted 表示 Whistle 记录了请求/响应错误或上游 TLS 失败。
	StateAborted State = "aborted"
	// StateIncomplete 表示已结束（或结束了但缺少结束时间）却有字段缺失或截断。
	StateIncomplete State = "incomplete"
)

// HeaderState 表示一侧 header block 是否可用。
type HeaderState string

const (
	// HeaderAvailable 表示 Whistle 提供了该侧 headers，entries 是观察顺序的完整或截断前缀。
	HeaderAvailable HeaderState = "available"
	// HeaderUnavailable 表示 Whistle 没有提供该侧 headers。
	HeaderUnavailable HeaderState = "unavailable"
)

// HeaderEntry 是一条规范化后的 header/trailer 条目。
//
// Name 是参与匹配的小写形式，OriginalName 保留有界观察拼写；重复 header 的多个值各自成条，
// 顺序与 Whistle 观察顺序一致，不能合并成一个逗号串。
type HeaderEntry struct {
	Name         string `json:"name"`
	OriginalName string `json:"originalName"`
	Value        string `json:"value"`
}

// HeaderBlock 是一侧 headers 或 trailers 的规范化结果。
//
// State 为 HeaderUnavailable 时 Entries 必须为空且 Truncated 为 false；Truncated 为 true
// 表示只保留了稳定观察顺序的完整条目前缀，必须同时带对应的 *-headers-truncated reason。
type HeaderBlock struct {
	State     HeaderState   `json:"state"`
	Entries   []HeaderEntry `json:"entries"`
	Truncated bool          `json:"truncated"`
}

// BodyState 是正文的可用性事实。
type BodyState string

const (
	// BodyAbsent 表示按 method/framing 可证明该侧本来就没有正文。
	BodyAbsent BodyState = "absent"
	// BodyEmpty 表示该侧正文长度为 0：Whistle 的字节信号（size/unzipSize）明确为 0 且没有捕获字节。
	//
	// 它与 Absent 的区别是证据来源：Empty 由“有可靠 0 字节信号”得出，Absent 由 method/framing
	// 证明该侧本来就没有正文（traffic-model.md §3.6）。
	BodyEmpty BodyState = "empty"
	// BodyAvailable 表示已存字节就是完整正文。
	BodyAvailable BodyState = "available"
	// BodyTruncated 表示只保留了完整正文的前缀。
	BodyTruncated BodyState = "truncated"
	// BodyInvalidBase64 表示 Whistle 给出的 base64 不是 canonical 编码，字节无法信任。
	BodyInvalidBase64 BodyState = "invalid-base64"
	// BodyUnavailable 表示正文不存在于当前记录中（被丢弃、尚未到达或格式不可解释）。
	BodyUnavailable BodyState = "unavailable"
)

// BodyPayload 是已存正文字节及其一次性 UTF-8 判定。
//
// UTF8 只在规范化时判一次；投影和过滤只读这个标志，不再各自解码，避免同一份字节在不同
// 消费点得出不同结论。
type BodyPayload struct {
	Bytes []byte
	UTF8  bool
}

// Body 是一侧正文的规范化结果。
//
// 组合约束：Empty/Available/Truncated 时 Payload 非 nil 且 len(Bytes)==StoredBytes；
// Available 还要求 StoredBytes==*TotalBytes；Absent/InvalidBase64/Unavailable 时 Payload 为
// nil、StoredBytes 为 0。TotalBytes 只在可证明时为非 nil。
type Body struct {
	State       BodyState
	Payload     *BodyPayload
	StoredBytes int
	// TotalBytes 是原始正文总字节数；不可证明时为 nil（例如上游只给了前缀）。
	TotalBytes *int
}

// Message 是一侧请求或响应的规范化结果。
type Message struct {
	Headers HeaderBlock
	// Trailers 复用 headers 的条目/上限语义；缺失不影响 headers 的完整性判断。
	Trailers HeaderBlock
	Body     Body
	// ContentType 来自该侧 headers 的 content-type，超长或类型不符时为 nil。
	ContentType *string
}

// TimingEntry 是 Whistle 实际提供的阶段耗时。
//
// DurationMs 用 float64 保留 Whistle 原始毫秒值的精度；它只表达阶段耗时，不替代
// startedAt/endedAt 的生命周期事实。
type TimingEntry struct {
	Name       string  `json:"name"`
	DurationMs float64 `json:"durationMs"`
}

// RuleScope 是一条命中规则的来源作用域。
//
// 只能由 Whistle 记录的 list 标识（`file`）精确映射得到；不从当前 active Record、请求
// 时间或规则正文推断，因为采集事实不能随之后的规则切换被改写。
type RuleScope string

const (
	// ScopeSession 表示命中来自 Session managed list。
	ScopeSession RuleScope = "session"
	// ScopeRecord 表示命中来自 active Record 的 managed list。
	ScopeRecord RuleScope = "record"
	// ScopeUnknown 表示来源是 Default、插件或其他 list，无法证明属于 w2x 作用域。
	ScopeUnknown RuleScope = "unknown"
)

// MatchedRule 是 Whistle 对该条 capture 观察到的一条命中规则。
//
// 它不是当前 active rules 列表，也不包含 matcher、内部 file/list 或逻辑规则名；Pattern/Raw
// 缺失时为 nil，不能返回前缀让调用方误认为拿到了完整 DSL。
type MatchedRule struct {
	Operator string    `json:"operator"`
	Scope    RuleScope `json:"scope"`
	Pattern  *string   `json:"pattern"`
	Raw      *string   `json:"raw"`
}

// Capture 是一条规范化后的流量记录。
//
// 它是 search/detail/replay 共用的领域事实，不是对外 DTO：source 引用、observation 和输出
// 预算由上层命令决定。MetadataIssues 为空时省略，只记录本条记录自身的归因。
type Capture struct {
	TrafficID string
	URL       *string
	Domain    *string
	ClientIP  *string
	Method    *string
	Status    *int
	Protocol  *string
	StartedAt string
	EndedAt   *string
	Timing    []TimingEntry
	Error     *string
	State     State
	// Tunnel 表示这是未解密的 HTTPS CONNECT 隧道记录，而不是一条已解密的 HTTPS 请求。
	//
	// 依据 Whistle 事实：隧道记录带 isHttps:true 且 method 为 CONNECT；已解密的 HTTPS 请求
	// 不带这个字段。没有它就只能靠 method 猜，无法区分“客户端只发了 CONNECT”。
	Tunnel         bool
	Request        Message
	Response       *Message
	MatchedRules   []MatchedRule
	Completeness   Completeness
	MetadataIssues []MetadataIssue
}
