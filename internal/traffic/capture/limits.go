package capture

// Limits 是规范化使用的容量上限。
//
// 生产只用 DefaultLimits；测试可以覆盖单个字段以覆盖边界。它不是公开配置面：没有 flag、
// 环境变量或本地 override 文件，也不能通过 Session 状态改变，否则同一份 Whistle 数据在不同
// 运行下会得出不同完整性结论。
type Limits struct {
	// BodyBytesPerSide 是一侧正文最多保留的前缀字节数，按 base64 解码前的原始字节计算。
	BodyBytesPerSide int
	Headers          HeaderLimits
	Rules            RuleLimits
	Metadata         MetadataLimits
}

// HeaderLimits 是一侧 headers/trailers 的条目与字节上限。
//
// 单 value 与整块分别计费：一个 64KiB 的 cookie 和 256 个普通 header 都会触发截断，但原因
// 不同，不能用一个总数糊在一起。
type HeaderLimits struct {
	EntriesPerSide    int
	NameBytes         int
	ValueBytes        int
	BlockBytesPerSide int
}

// RuleLimits 是 matchedRules 扁平化后的条目与字节上限。
type RuleLimits struct {
	OperatorBytes int
	PatternBytes  int
	RawBytes      int
	ItemBytes     int
	Items         int
	TotalBytes    int
}

// MetadataLimits 是元数据字段上限。
type MetadataLimits struct {
	URLBytes         int
	ShortStringBytes int
	ErrorBytes       int
	TimingEntries    int
}

// DefaultLimits 返回生产默认上限（完整边界见 docs/traffic-model.md）。
//
// 3 MiB 的正文前缀上限同时是过滤器的单字段上限；两者必须一致，否则过滤能读到的字节和
// 投影能输出的字节会互相矛盾。
func DefaultLimits() Limits {
	return Limits{
		BodyBytesPerSide: 3 * 1024 * 1024,
		Headers: HeaderLimits{
			EntriesPerSide:    256,
			NameBytes:         256,
			ValueBytes:        64 * 1024,
			BlockBytesPerSide: 128 * 1024,
		},
		Rules: RuleLimits{
			OperatorBytes: 128,
			PatternBytes:  32 * 1024,
			RawBytes:      64 * 1024,
			ItemBytes:     128 * 1024,
			Items:         512,
			TotalBytes:    4 * 1024 * 1024,
		},
		Metadata: MetadataLimits{
			URLBytes:         32 * 1024,
			ShortStringBytes: 8 * 1024,
			ErrorBytes:       8 * 1024,
			TimingEntries:    64,
		},
	}
}
