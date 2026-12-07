package capture

// Reason 是单条 capture 的完整性 reason。
//
// 这是闭合集合：既不重复 source/collector 级别的观察缺口，也不表达“请求还没结束”这类没有
// 具体字段损失的状态。顺序固定，输出必须按本文件顺序去重，避免不同解析路径产生不稳定的
// reasons 数组。
type Reason string

const (
	// ReasonBodyMissing 表示该侧确实有正文，但当前记录里没有可用字节。
	//
	// 典型来源：Whistle 超过上限整段丢弃正文（base64 缺失但 size>0）、gzip 响应 endTime
	// 已到但正文尚未生成、base64 非 canonical。
	ReasonBodyMissing Reason = "body-missing"
	// ReasonHeadersMissing 表示请求已结束但 Whistle 没有提供该侧 headers。
	ReasonHeadersMissing Reason = "headers-missing"
	// ReasonRulesMissing 表示 Whistle 没有提供 `rules` 字段，命中规则未知而非“没有命中”。
	ReasonRulesMissing Reason = "rules-missing"
	// ReasonMetadataMissing 表示元数据字段缺失或非法（例如结束时间不可解析）。
	ReasonMetadataMissing Reason = "metadata-missing"
	// ReasonRequestHeadersTruncated 表示请求 header block 只保留了前缀。
	ReasonRequestHeadersTruncated Reason = "request-headers-truncated"
	// ReasonResponseHeadersTruncated 表示响应 header block 只保留了前缀。
	ReasonResponseHeadersTruncated Reason = "response-headers-truncated"
	// ReasonRequestBodyTruncated 表示请求正文只保留了前缀。
	ReasonRequestBodyTruncated Reason = "request-body-truncated"
	// ReasonResponseBodyTruncated 表示响应正文只保留了前缀。
	ReasonResponseBodyTruncated Reason = "response-body-truncated"
	// ReasonRulesTruncated 表示命中规则条目、字段或总字节只保留了前缀。
	ReasonRulesTruncated Reason = "rules-truncated"
	// ReasonMetadataTruncated 表示某个元数据字段因超限或取值/顺序非法被置空或丢弃。
	ReasonMetadataTruncated Reason = "metadata-truncated"
	// ReasonCaptureLimit 表示整条 capture 曾被降级为最小骨架。
	//
	// w2x 不把 capture 落盘，因此规范化不会产生它；该值仍是公开 reason 闭合集合的一员。
	ReasonCaptureLimit Reason = "capture-limit"
	// ReasonProjectionLimit 表示所选投影超出单 item 预算，输出已降级为只含身份的最小项。
	ReasonProjectionLimit Reason = "projection-limit"
)

// reasons 是闭合集合的固定输出顺序。
var reasons = [...]Reason{
	ReasonBodyMissing,
	ReasonHeadersMissing,
	ReasonRulesMissing,
	ReasonMetadataMissing,
	ReasonRequestHeadersTruncated,
	ReasonResponseHeadersTruncated,
	ReasonRequestBodyTruncated,
	ReasonResponseBodyTruncated,
	ReasonRulesTruncated,
	ReasonMetadataTruncated,
	ReasonCaptureLimit,
	ReasonProjectionLimit,
}

// Completeness 是一条记录或一次查询的完整性事实。
//
// Complete 为 false 且 Reasons 为空是合法状态：它表示“已知不完整但目前没有具体的字段损失
// reason”（例如请求仍在进行）。因此不能用 len(Reasons)==0 反推 complete。
type Completeness struct {
	Complete bool     `json:"complete"`
	Reasons  []Reason `json:"reasons"`
}

// FreezeCompleteness 按闭合集合顺序去重 reasons 并计算 complete。
//
// complete 只在调用方声明完整且没有任何 reason 时为 true；返回的 Reasons 永远是非 nil 切片，
// 保证 JSON 输出 `[]` 而不是 `null`。
func FreezeCompleteness(complete bool, reasons []Reason) Completeness {
	present := make(map[Reason]bool, len(reasons))
	for _, reason := range reasons {
		present[reason] = true
	}
	ordered := make([]Reason, 0, len(present))
	for _, reason := range reasonsInOrder {
		if present[reason] {
			ordered = append(ordered, reason)
		}
	}
	return Completeness{Complete: complete && len(ordered) == 0, Reasons: ordered}
}

// Add 返回在 c 基础上追加 reasons 后的完整性事实。
//
// 追加任一 reason 都会使 complete 变成 false；已存在的原因按闭合集合顺序重新排列，重复原因
// 只出现一次。调用方不需要自己维护去重，否则不同命令可能对同一记录给出不同 reasons 顺序。
func (c Completeness) Add(added ...Reason) Completeness {
	if len(added) == 0 {
		return FreezeCompleteness(c.Complete, c.Reasons)
	}
	merged := make([]Reason, 0, len(c.Reasons)+len(added))
	merged = append(merged, c.Reasons...)
	merged = append(merged, added...)
	return FreezeCompleteness(c.Complete, merged)
}

// reasonsInOrder 是 reasons 数组的只读视图，避免 FreezeCompleteness 每次复制。
var reasonsInOrder = reasons[:]
