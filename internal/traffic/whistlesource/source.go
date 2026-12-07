// Package whistlesource 把 get-data 适配器的记录映射成规范化层的输入事实。
//
// 职责边界：本包只做“形状翻译”——把 `getdata.Record` 里已经原样保留的 Whistle 事实
// （缺失/null/类型不符/数字/字符串）改写成 `capture.Source`，不判断字段能否用、不做容量
// 截断、不决定完整性结论，也不读 Whistle 或落盘。
//
// 为什么不把映射放进 `capture` 或 `getdata`：规范化层不 import Whistle 适配器，适配器也不
// import 领域层——Whistle 的 JSON 形状与规范化需要的形状会各自演进，中间必须有显式边界。
// 本包同时依赖两者，是唯一知道“get-data 的哪个字段对应 capture.Source 的哪个字段”的地方。
package whistlesource

import (
	"w2x/internal/traffic/capture"
	"w2x/internal/whistle/getdata"
)

// FromRecord 把一条 get-data 记录映射成 `capture.Source`。
//
// 映射是全域函数：任何一条能被适配器解析出来的记录都能映射，不会在这里失败或丢弃字段。
// 记录是否可用于规范化由 `capture.Normalize` 判定（只有 traffic ID、startTime 与 req 对象
// 会让单条记录失败），因此调用方拿到错误时应按“这一条不可用”处理，而不是整页失败。
//
// 记录里缺失的事实一律映射成 `capture.Missing()`，显式 null 映射成 `capture.Null()`：
// 两者在规范化层的含义不同（例如 endTime 的缺失表示仍在进行，null 表示字段不可用）。
func FromRecord(record getdata.Record) capture.Source {
	return capture.Source{
		ID:            record.ID,
		URL:           value(record.URL),
		StartTime:     value(record.StartTime),
		EndTime:       value(record.EndTime),
		IsHTTPS:       record.IsHTTPS,
		RequestError:  record.ReqError,
		ResponseError: record.ResError,
		CaptureError:  record.CaptureError,
		FromComposer:  record.FromComposer,
		Request:       requestSource(record.Req),
		Response:      responseSource(record.Res),
		Rules:         rulesSource(record.Rules),
		ErrMsg:        value(record.ErrMsg),
		TTFB:          value(record.TTFB),
		DNSTime:       value(record.DNSTime),
		HTTPSTime:     value(record.HTTPSTime),
		RequestTime:   value(record.RequestTime),
		ResponseTime:  value(record.ResponseTime),
	}
}

// value 把一个字段观测类型改写成规范化层的事实。
//
// getdata.Field 与 capture.Value 是两套独立类型：适配器不能 import 领域层，所以这里必须
// 显式映射。FieldOther 只在字段是对象/数组时出现（headers、rules 已单独映射），保留成
// Other 让规范化层记 invalid-type，而不是悄悄当成缺失。
func value(field getdata.Field) capture.Value {
	switch field.Kind() {
	case getdata.FieldNull:
		return capture.Null()
	case getdata.FieldString:
		text, _ := field.Text()
		return capture.Str(text)
	case getdata.FieldNumber:
		number, _ := field.Number()
		return capture.Num(number)
	case getdata.FieldBool:
		flag, _ := field.Boolean()
		return capture.Bool(flag)
	case getdata.FieldOther:
		return capture.Other()
	default:
		return capture.Missing()
	}
}

// requestSource 映射请求侧；适配器没有给出可用 req 对象时返回 nil。
//
// nil 与“空对象”不同：规范化层把 nil 判成整条记录不可用（`$.req`），而空对象只是所有
// 字段缺失。
func requestSource(side *getdata.RequestSide) *capture.RequestSource {
	if side == nil {
		return nil
	}
	return &capture.RequestSource{
		Method:      value(side.Method),
		IP:          value(side.IP),
		HTTPVersion: value(side.HTTPVersion),
		Headers:     headerSource(side.Headers),
		Trailers:    headerSource(side.Trailers),
		Body:        bodySource(side.Body),
	}
}

// responseSource 映射响应侧；适配器没有给出可用 res 对象时返回 nil。
func responseSource(side *getdata.ResponseSide) *capture.ResponseSource {
	if side == nil {
		return nil
	}
	return &capture.ResponseSource{
		StatusCode: value(side.StatusCode),
		Headers:    headerSource(side.Headers),
		Trailers:   headerSource(side.Trailers),
		Body:       bodySource(side.Body),
	}
}

// headerSource 映射一侧 headers/trailers。
//
// Fields 必须原样按观察顺序复制：规范化按这个顺序保留“完整条目前缀”，重新排序会让截断
// 结果与 Whistle 的观察顺序不一致。RawNames 也复制一份，避免调用方之后修改记录把已经
// 规范化的 capture 事实改掉。
//
// “键缺失”与“键是 null / 不是对象”都映射成 Present=false：按 traffic-model.md §2 的约定，
// 这两种事实都无法还原出一条 header，规范化只按缺失处理，不需要再分一层。
func headerSource(block getdata.HeaderBlock) capture.HeaderSource {
	source := capture.HeaderSource{Present: block.Present}
	if len(block.Fields) > 0 {
		source.Fields = make([]capture.HeaderField, 0, len(block.Fields))
		for _, field := range block.Fields {
			source.Fields = append(source.Fields, capture.HeaderField{
				Name:    field.Name,
				Values:  field.Values,
				Invalid: field.Invalid,
			})
		}
	}
	if len(block.RawNames) > 0 {
		source.RawNames = make(map[string]string, len(block.RawNames))
		for name, original := range block.RawNames {
			source.RawNames[name] = original
		}
	}
	return source
}

// bodySource 映射一侧正文事实。
//
// base64 与 size/unzipSize 都只是事实，映射不解码、不截断、不把“被丢弃的正文”改写成空正文：
// 规范化层要用 size 信号区分“本来没有正文”和“正文被整段丢弃”。
func bodySource(body getdata.Body) capture.BodySource {
	return capture.BodySource{
		Text:      value(body.Text),
		Base64:    value(body.Base64),
		Size:      value(body.Size),
		UnzipSize: value(body.UnzipSize),
	}
}

// rulesSource 映射命中规则；适配器标记 rules 缺失/不是对象时 Present=false。
func rulesSource(rules getdata.Rules) capture.RulesSource {
	source := capture.RulesSource{Present: rules.Present}
	if len(rules.Groups) > 0 {
		source.Groups = make([]capture.RuleGroup, 0, len(rules.Groups))
		for _, group := range rules.Groups {
			source.Groups = append(source.Groups, capture.RuleGroup{
				Operator: group.Operator,
				Top:      ruleEntry(group.Top),
				List:     ruleEntries(group.List),
			})
		}
	}
	return source
}

// ruleEntries 复制 list 条目；空 list 保持 nil，让规范化层回退到顶层条目。
func ruleEntries(entries []getdata.RuleEntry) []capture.RuleEntry {
	if len(entries) == 0 {
		return nil
	}
	list := make([]capture.RuleEntry, 0, len(entries))
	for _, entry := range entries {
		list = append(list, ruleEntry(entry))
	}
	return list
}

// ruleEntry 映射单条命中规则；非对象条目保留 Invalid，规范化层会丢弃并记 rules-truncated。
func ruleEntry(entry getdata.RuleEntry) capture.RuleEntry {
	return capture.RuleEntry{
		Invalid:    entry.Invalid,
		File:       value(entry.File),
		RawPattern: value(entry.RawPattern),
		Raw:        value(entry.Raw),
	}
}
