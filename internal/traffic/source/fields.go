package source

import (
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
)

// fieldNames 是过滤字段到 capture 字段读取面的唯一对照。
//
// 两边都是闭合集合，且名字与取值形状完全一致（`traffic-filter.md` §1 与 `traffic-model.md` §8）：
// status 是十进制字符串、header 按观察顺序拼成 `name: value` 行、body 是已存字节的 replacement
// decoding。因此这里只做名称转换，不复制任何取值逻辑——规范化层的语义一变，过滤读到的文本就跟着变。
var fieldNames = map[filter.Field]capture.FieldName{
	filter.FieldURL:        capture.FieldURL,
	filter.FieldDomain:     capture.FieldDomain,
	filter.FieldMethod:     capture.FieldMethod,
	filter.FieldStatus:     capture.FieldStatus,
	filter.FieldReqHeaders: capture.FieldRequestHeaders,
	filter.FieldResHeaders: capture.FieldResponseHeaders,
	filter.FieldReqBody:    capture.FieldRequestBody,
	filter.FieldResBody:    capture.FieldResponseBody,
}

// Fields 把一条规范化后的 capture 接到 `filter.Fields` 上。
//
// 三态一一对应：capture.FieldAvailable → filter.FieldAvailable，capture.FieldTruncated →
// filter.FieldTruncated（前缀命中仍可证明 true，未命中只能 unknown），其余一律 unavailable。
// 不做任何近似：把截断当完整会让过滤器把“没在前缀里出现”错误地判成 false。
//
// filter 的字段集合与 fieldNames 一致；若将来 filter 新增字段而这里没有映射，`FieldValue` 返回
// unavailable（保守未知），并有单测遍历 `filter.AllFields` 保证不会静默漏配。
func Fields(record capture.Capture) filter.Fields { return captureFields{record: record} }

// captureFields 是一次求值的字段读取面。
//
// 它按值持有 capture：过滤器只读，不会在求值过程中改写 capture，也不会跨条复用同一个实例。
type captureFields struct {
	record capture.Capture
}

// FieldValue 见 filter.Fields。
func (f captureFields) FieldValue(name filter.Field) filter.FieldValue {
	target, ok := fieldNames[name]
	if !ok {
		return filter.UnavailableField()
	}
	value, ok := f.record.Field(target)
	if !ok {
		return filter.UnavailableField()
	}
	switch value.State {
	case capture.FieldAvailable:
		return filter.AvailableField(value.Text)
	case capture.FieldTruncated:
		return filter.TruncatedField(value.Text)
	default:
		return filter.UnavailableField()
	}
}
