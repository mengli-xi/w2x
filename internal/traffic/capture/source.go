package capture

// Kind 是一个 Whistle 字段观测到的 JSON 类型。
type Kind uint8

const (
	// KindMissing 表示 Whistle 没有提供这个键（而不是提供了 null）。
	KindMissing Kind = iota
	// KindNull 表示键存在且值为 null。
	KindNull
	// KindString 表示字符串。
	KindString
	// KindNumber 表示数字（JSON number）。
	KindNumber
	// KindBool 表示布尔值。
	KindBool
	// KindOther 表示键存在但不是上述标量（对象、数组等）。
	KindOther
)

// Value 是一个 Whistle 字段的观测事实。
//
// 规范化必须区分“键不存在”和“存在但类型不符”：前者通常只是可选字段缺失，后者要记
// metadata issue 并降级该字段；个别字段（endTime、req.ip）还会因 null 与否得出不同结论。
// 因此不能用 Go 零值表达缺失，一律通过下面的构造函数生成。
type Value struct {
	kind Kind
	str  string
	num  float64
	b    bool
}

// Missing 表示 Whistle 没有提供该键。
func Missing() Value { return Value{kind: KindMissing} }

// Null 表示键存在且值为 null。
func Null() Value { return Value{kind: KindNull} }

// Str 构造一个字符串事实。
func Str(value string) Value { return Value{kind: KindString, str: value} }

// Num 构造一个数字事实。
func Num(value float64) Value { return Value{kind: KindNumber, num: value} }

// Bool 构造一个布尔事实。
func Bool(value bool) Value { return Value{kind: KindBool, b: value} }

// Other 表示键存在但不是标量类型（对象、数组等）。
func Other() Value { return Value{kind: KindOther} }

// Kind 返回观测类型。
func (v Value) Kind() Kind { return v.kind }

// Text 返回字符串值；类型不是字符串时 ok 为 false。
func (v Value) Text() (string, bool) {
	if v.kind != KindString {
		return "", false
	}
	return v.str, true
}

// Number 返回数字值；类型不是数字时 ok 为 false。
func (v Value) Number() (float64, bool) {
	if v.kind != KindNumber {
		return 0, false
	}
	return v.num, true
}

// Boolean 返回布尔值；类型不是布尔时 ok 为 false。
func (v Value) Boolean() (bool, bool) {
	if v.kind != KindBool {
		return false, false
	}
	return v.b, true
}

// HeaderField 是 Whistle headers/trailers 对象里的一个观察条目。
//
// Whistle 的 headers 是 JSON 对象，只有保留 Fields 的顺序才能实现“按稳定观察顺序保留完整
// 条目前缀”。一个名字下的多个值必须分别成条，不能提前合并。
type HeaderField struct {
	// Name 是 Whistle 记录的 header 名原始拼写。
	Name string
	// Values 是一个或多个值。
	Values []string
	// Invalid 表示该条目的值不是 string 或 string 数组（规范化按截断处理）。
	Invalid bool
}

// HeaderSource 是某一侧 headers 或 trailers 的原始观察。
type HeaderSource struct {
	// Present 为 false 表示 Whistle 没提供该键（请求已结束时记 headers-missing）。
	Present bool
	// Fields 保留 Whistle JSON 中的观察顺序。
	Fields []HeaderField
	// RawNames 把 header 名映射到观察到的原始大小写。
	//
	// 查不到映射不算错误：Whistle 只在部分版本/路径写 rawHeaderNames，缺失时回退到 Fields
	// 的 Name，不能因此丢掉 header。
	RawNames map[string]string
}

// BodySource 是 Whistle 对某一侧正文的原始观察。
type BodySource struct {
	// Text 是 Whistle 的 body 字段：可能是空串、合成文本（aborted/错误栈）、false，或零长正文
	// 记录的 null（`formatBuffer(null)`，契约 §10）。
	Text Value
	// Base64 是 get-data 读出的 canonical base64；缺失表示 Whistle 当前没有保留该正文。
	Base64 Value
	// Size 是 Whistle 统计的传输字节数（req.size/res.size）。
	Size Value
	// UnzipSize 是解压后的字节数，Whistle 只在它不等于 Size 时记录。
	UnzipSize Value
}

// byteSignal 返回可证明该侧正文非空的字节数信号。
//
// 依据 Whistle 2.10.9 lib/inspectors/data.js：正文被整段丢弃（超出上限或 strict 模式）后
// base64 缺失，但 size/unzipSize 仍记录真实字节数。没有这个信号，本地只能按 framing 猜
// “本来就没有正文”，从而把丢失的正文误报成 absent。
func (b BodySource) byteSignal() int {
	signal := 0
	for _, value := range []Value{b.Size, b.UnzipSize} {
		if number, ok := value.Number(); ok && number > 0 && number <= maxBodySignal {
			if int(number) > signal {
				signal = int(number)
			}
		}
	}
	return signal
}

// maxBodySignal 是 size/unzipSize 的可信上界（8 GiB）。
//
// 超过它的数字只可能是异常数据；把它当正文长度会把内存和计数带进无意义区间，因此忽略。
const maxBodySignal = 8 << 30

// zeroLength 判断 Whistle 是否明确记录了该侧为零长正文。
//
// 依据契约 §10：零长正文写 `body:false`/`null`/`""` 且该侧 `size` 为 0；正文被整段丢弃时
// `body` 同样是这些“没有内容”形态，但 `size` 仍是完整字节数。因此只有 `size` 是可读数字且恰为 0、
// `unzipSize` 缺失或也为 0 时才算可靠证据；`size` 缺失/null/非数字、或 `unzipSize` 非零（两个信号
// 矛盾）时一律不下结论，交给 framing 与 byteSignal 判定，避免把“还没读到”“被丢弃”或异常数据误报成
// 空正文。
func (b BodySource) zeroLength() bool {
	size, ok := b.Size.Number()
	if !ok || size != 0 {
		return false
	}
	switch b.UnzipSize.Kind() {
	case KindMissing:
		return true
	case KindNumber:
		unzip, _ := b.UnzipSize.Number()
		if unzip != 0 {
			return false
		}
		return true
	default:
		return false
	}
}

// RequestSource 是一条记录中请求侧的原始事实。
type RequestSource struct {
	Method      Value
	IP          Value
	HTTPVersion Value
	Headers     HeaderSource
	Trailers    HeaderSource
	Body        BodySource
}

// ResponseSource 是一条记录中响应侧的原始事实。
type ResponseSource struct {
	StatusCode Value
	Headers    HeaderSource
	Trailers   HeaderSource
	Body       BodySource
}

// RuleEntry 是 Whistle `rules` 里的一条命中条目。
type RuleEntry struct {
	// Invalid 表示该条目不是对象（规范化时丢弃并记 rules-truncated）。
	Invalid    bool
	File       Value
	RawPattern Value
	Raw        Value
}

// RuleGroup 是一个 operator 及其命中条目。
//
// Whistle 的 operator 可能携带 list：非空 list 已经按 observed order 代表该 operator 的全部
// 命中项，此时顶层条目不能重复计入；list 缺失或为空才回退到顶层条目。
type RuleGroup struct {
	Operator string
	Top      RuleEntry
	List     []RuleEntry
}

// RulesSource 是 Whistle `rules` 字段的观察。
type RulesSource struct {
	// Present 为 false 表示 Whistle 没有提供 rules（记 rules-missing，不能当成“没有命中”）。
	Present bool
	Groups  []RuleGroup
}

// Source 是一条 Whistle 记录的输入事实。
//
// 它刻意不复用 getdata.Record：适配器的解析形状和规范化需要的形状会各自演进，中间用显式
// 映射隔开，避免 Whistle 字段变化直接渗进领域层。字段全部表达“Whistle 说了什么”，不含任何
// w2x 计算出的结论。
type Source struct {
	// ID 是 Whistle 的 traffic ID 原值（有界非空字符串）。
	ID  string
	URL Value
	// StartTime 是 Whistle 必需的 startTime（有限毫秒数），缺失或非法会让规范化失败。
	StartTime Value
	// EndTime 缺失/null 表示请求仍在进行；非法数值只降级为 endedAt=null 并记 metadata issue。
	EndTime Value
	// IsHTTPS 是 Whistle 隧道记录的 isHttps:true；已解密的 HTTPS 请求不带这个字段。
	IsHTTPS       bool
	RequestError  bool
	ResponseError bool
	// CaptureError 是 Whistle 记录的上游 TLS 失败 sentinel（tunnel captureError:true）。
	CaptureError bool
	// FromComposer 是 Whistle 的 fc 标记：这条记录来自 composer（可能是 w2x replay）。
	//
	// 规范化不使用它，但 source 层需要该事实来区分“设备流量”和“w2x 自己发出的重放”。
	FromComposer bool
	Request      *RequestSource
	// Response 为 nil 表示 Whistle 完全没有 res 对象。
	Response     *ResponseSource
	Rules        RulesSource
	ErrMsg       Value
	TTFB         Value
	DNSTime      Value
	HTTPSTime    Value
	RequestTime  Value
	ResponseTime Value
}
