package cli

import (
	"context"

	"w2x/internal/protocol"
)

// 可收集 stream 的写输出实现。
//
// 与 runStream（观察 stream，逐帧直出、只在终态汇总注解）不同，这里多了一条 JSON 聚合路径：
// 有限枚举命令默认把 items 收集成 data 数组，并同时受 maxItems/maxBytes 两个上限约束。两种 stream
// 共用同一个 Handler.Stream 与 ItemSink 端口，因此命令层不需要知道当前是哪个格式。

// runCollect 按格式分派可收集 stream 的输出路径。
func runCollect(ctx context.Context, w *protocol.Writer, p *plan, trace *commandTrace) (code int) {
	switch w.Format {
	case protocol.FormatJSON:
		return runCollectJSON(ctx, w, p, trace)
	case protocol.FormatText:
		return runCollectText(ctx, w, p, trace)
	default:
		return runCollectNDJSON(ctx, w, p, trace)
	}
}

// runCollectJSON 把 items 聚合进单个 success envelope。
//
// 超限时先丢弃已缓存数据再报错：不能返回一个被截断却声称完整的数组。恢复 hint 由模块注册信息生成，
// 保证 Agent 拿到的 argv 一定指向本命令的可执行形式。
func runCollectJSON(ctx context.Context, w *protocol.Writer, p *plan, trace *commandTrace) int {
	desc := p.module.Descriptor
	policy := p.module.Collection
	sink := &jsonSink{module: p.module, policy: policy}
	end, herr := invokeStream(ctx, p, sink)
	if herr == nil {
		// 终态复核完整 envelope：warnings/hints 只有在 handler 返回后才确定，它们是 maxBytes 的一部分。
		bytes, err := collectionBytes(desc, sink.items, end.Warnings, end.Hints)
		switch {
		case err != nil:
			herr = err
		case bytes > policy.MaxBytes:
			herr = jsonLimitError(sink.processed, len(sink.items), policy.MaxBytes, limitKindBytes, bytes)
		}
	}
	if herr != nil {
		e := protocol.FromError(herr)
		trace.record(e)
		hints := append([]protocol.Hint(nil), end.Hints...)
		if e.Code == protocol.CodeJSONLimitExceeded {
			// 只有聚合上限可以用换格式解决；item 上限换格式也修不好，因此这里不接 e.Hints 的 NDJSON 建议。
			var rerun []string
			if p.handler.RerunArgv != nil {
				rerun = p.handler.RerunArgv()
			}
			hints = append(hints, ndjsonRerunHint(p.module, rerun))
		} else {
			hints = append(hints, e.Hints...)
		}
		return finish(w.WriteError(&desc, e, end.Warnings, hints), e.Category.ExitCode())
	}
	meta := protocol.Object{"count": len(sink.items), "partial": false}
	return finish(w.WriteCollection(desc, sink.items, end.Warnings, end.Hints, meta), protocol.ExitOK)
}

// runCollectNDJSON 逐条输出 item，start 帧在消费第一个 item 之前写出。
func runCollectNDJSON(ctx context.Context, w *protocol.Writer, p *plan, trace *commandTrace) int {
	stream := w.Stream(p.module.Descriptor)
	if err := stream.Start(nil); err != nil {
		return protocol.ExitFailure
	}
	sink := &ndjsonSink{stream: stream, limit: p.module.MaxItemBytes}
	end, herr := invokeStream(ctx, p, sink)
	meta := protocol.Object{}
	for key, value := range end.Meta {
		meta[key] = value
	}
	meta["count"] = stream.Count()
	if herr == nil {
		meta["partial"] = false
		meta["itemStreamComplete"] = true
	}
	if herr != nil {
		e := protocol.FromError(herr)
		trace.record(e)
		// partial 只表示“已交付至少一条且 stream 未完整结束”，与 count 一起描述真实交付范围。
		meta["partial"] = stream.Count() > 0
		meta["itemStreamComplete"] = false
		if e.Code == protocol.CodeItemLimitExceeded {
			// 单独标记 validation：被拒 item 不计入 count，调用方不应把它当成迭代中途失败。
			meta["failurePhase"] = "validation"
		}
		hints := append(append([]protocol.Hint(nil), end.Hints...), e.Hints...)
		if e.Category == protocol.CategoryOutput {
			_ = stream.End(e, end.Warnings, hints, meta)
			return protocol.ExitFailure
		}
		return finish(stream.End(e, end.Warnings, hints, meta), e.Category.ExitCode())
	}
	return finish(stream.End(nil, end.Warnings, end.Hints, meta), protocol.ExitOK)
}

// runCollectText 逐项渲染，空集合用注册的 EmptyText，外层注解跟在 item 之后。
func runCollectText(ctx context.Context, w *protocol.Writer, p *plan, trace *commandTrace) int {
	stream := w.Stream(p.module.Descriptor)
	if err := stream.Start(nil); err != nil {
		return protocol.ExitFailure
	}
	sink := &textSink{stream: stream, limit: p.module.MaxItemBytes}
	end, herr := invokeStream(ctx, p, sink)
	if herr != nil {
		e := protocol.FromError(herr)
		trace.record(e)
		hints := append(append([]protocol.Hint(nil), end.Hints...), e.Hints...)
		return finish(stream.End(e, end.Warnings, hints, protocol.Object{"count": sink.count}), e.Category.ExitCode())
	}
	if sink.count == 0 {
		if err := stream.WriteText(p.module.Collection.EmptyText); err != nil {
			return protocol.ExitFailure
		}
	}
	if err := stream.WriteText(textAnnotations(end.Warnings, end.Hints)); err != nil {
		return protocol.ExitFailure
	}
	return finish(stream.End(nil, end.Warnings, end.Hints, protocol.Object{"count": sink.count}), protocol.ExitOK)
}

// jsonSink 收集 JSON 聚合的 items，并在加入新 item 前检查两个上限。
//
// processed 计“已通过 item 校验”的条数（含触发上限的那一条），buffered 只计真正进入数组的条数，
// 与 command-dispatch 的计数语义一致。
type jsonSink struct {
	module    *Module
	policy    *CollectionPolicy
	items     []any
	processed int
}

// Emit 接收一条 item；返回错误即要求 handler 停止继续产出。
func (s *jsonSink) Emit(data any, _ string) error {
	if err := checkItemLimit(data, "", protocol.FormatJSON, s.module.MaxItemBytes, s.processed); err != nil {
		return err
	}
	s.processed++
	if len(s.items)+1 > s.policy.MaxItems {
		return jsonLimitError(s.processed, len(s.items), s.policy.MaxItems, limitKindItems, 0)
	}
	candidate := make([]any, len(s.items)+1)
	copy(candidate, s.items)
	candidate[len(s.items)] = data
	bytes, err := collectionBytes(s.module.Descriptor, candidate, nil, nil)
	if err != nil {
		return err
	}
	if bytes > s.policy.MaxBytes {
		return jsonLimitError(s.processed, len(s.items), s.policy.MaxBytes, limitKindBytes, bytes)
	}
	s.items = candidate
	return nil
}

// ndjsonSink 逐条写 item 帧；item 上限在写出前检查，被拒 item 不增加 count。
type ndjsonSink struct {
	stream *protocol.Stream
	limit  int
}

// Emit 写一条 item 帧。
func (s *ndjsonSink) Emit(data any, text string) error {
	if err := checkItemLimit(data, text, protocol.FormatNDJSON, s.limit, s.stream.Count()); err != nil {
		return err
	}
	return s.stream.Item(data, text)
}

// textSink 逐条写已渲染的文本块。
type textSink struct {
	stream *protocol.Stream
	limit  int
	count  int
}

// Emit 写一条 item 的文本块。
func (s *textSink) Emit(data any, text string) error {
	if err := checkItemLimit(data, text, protocol.FormatText, s.limit, s.count); err != nil {
		return err
	}
	s.count++
	return s.stream.Item(data, text)
}

// invokeStream 调用 handler 并把 panic 转成 internal 错误。
//
// panic 不能逃出命令层：否则既没有终态帧，也可能把 panic 文本（含内部路径）带到 stderr。
func invokeStream(ctx context.Context, p *plan, out ItemSink) (end StreamEnd, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
		}
	}()
	return p.handler.Stream(ctx, p.args, out)
}

// 聚合上限的种类，进入 CLI_JSON_LIMIT_EXCEEDED 的 details.limitKind。
const (
	limitKindItems = "items"
	limitKindBytes = "bytes"
)

// checkItemLimit 在写出前校验单个 item 的字节上限。
//
// JSON/NDJSON 计量 canonical JSON 字节（含嵌套 warnings/hints），text 计量渲染后的文本字节：
// 两种格式下调用方看到的“这一条”就是计量对象，不能用 pretty 或事件封装的膨胀掩盖超限。
func checkItemLimit(data any, text string, format protocol.Format, limit, index int) error {
	if limit <= 0 {
		return nil
	}
	var bytes int
	if format == protocol.FormatText {
		bytes = len(text)
	} else {
		encoded, err := protocol.MarshalValue(data)
		if err != nil {
			return err
		}
		bytes = len(encoded)
	}
	if bytes <= limit {
		return nil
	}
	return protocol.NewError(protocol.CategoryUsage, protocol.CodeItemLimitExceeded,
		"Stream item output limit exceeded",
		protocol.Object{"index": index, "bytes": bytes, "limit": limit})
}

// collectionBytes 返回 JSON 聚合 envelope 的 canonical 字节数。
func collectionBytes(desc protocol.Descriptor, items []any, warnings []protocol.Warning, hints []protocol.Hint) (int, error) {
	if items == nil {
		items = []any{}
	}
	encoded, err := protocol.MarshalValue(successEnvelopeFor(desc, items, warnings, hints))
	if err != nil {
		return 0, err
	}
	return len(encoded), nil
}

// successEnvelopeFor 是与 protocol.Writer 中 JSON 成功 envelope 同字段集的构造器。
//
// 它只用于上限测量，字节长度因此必须与真正写出的 envelope 相同：字段集合与取值一一对应，
// key 的排列顺序不影响长度。写路径仍然只走 protocol.Writer.WriteCollection。
func successEnvelopeFor(desc protocol.Descriptor, items []any, warnings []protocol.Warning, hints []protocol.Hint) protocol.Object {
	if warnings == nil {
		warnings = []protocol.Warning{}
	}
	if hints == nil {
		hints = []protocol.Hint{}
	}
	return protocol.Object{
		"protocolVersion": protocol.Version,
		"ok":              true,
		"command":         desc,
		"data":            items,
		"warnings":        warnings,
		"hints":           hints,
		"meta":            protocol.Object{"count": len(items), "partial": false},
	}
}

// jsonLimitError 构造聚合超限错误。
//
// bytes 只在 bytes 维度超限时给出：items 维度超限时具体 envelope 大小没有诊断价值。
func jsonLimitError(processed, buffered, limit int, limitKind string, bytes int) *protocol.Error {
	details := protocol.Object{
		"processedCount":    processed,
		"bufferedItemCount": buffered,
		"limit":             limit,
		"limitKind":         limitKind,
	}
	if bytes > 0 {
		details["bytes"] = bytes
	}
	return protocol.NewError(protocol.CategoryUsage, protocol.CodeJSONLimitExceeded,
		"JSON output limit exceeded", details)
}

// ndjsonRerunHint 由已注册命令路径与本次显式 flag 生成 NDJSON 重跑建议。
//
// argv 来自 Module.Path 与 Handler.RerunArgv（结构化的已解析 flag），不拼接原始命令行或用户输入：
// hint 是给 Agent 直接执行的命令，任何字符串拼接都可能把它变成另一条命令。作用域 flag 必须保留，
// 否则 `rules list --record login` 的重跑建议会变成 Session 作用域的列表。
func ndjsonRerunHint(module *Module, rerun []string) protocol.Hint {
	hint := protocol.Hint{
		Code:    protocol.CodeUseNDJSON,
		Kind:    protocol.HintRecovery,
		Message: "Use --format ndjson to stream the same items without JSON aggregation.",
	}
	args := append(append([]string(nil), rerun...), "--format", string(protocol.FormatNDJSON))
	if argv, err := protocol.ApplicationArgv(module.Path, args...); err == nil {
		hint.Command = &protocol.HintCommand{Argv: argv}
	}
	return hint
}

// textAnnotations 把外层警告与建议渲染成 text 尾部注解。
//
// 可收集 stream 用它输出整个命令的外层注解（嵌套注解已写在各自 item 的文本块里）；观察 stream
// 用它承载 end 帧的 warnings/hints，因为 protocol.Stream.End 的 text 分支不写这两类信息。
// 两种情况都不能把外层注解混进某个 item。
func textAnnotations(warnings []protocol.Warning, hints []protocol.Hint) string {
	text := ""
	for _, warning := range warnings {
		text += "Warning [" + warning.Code + "]: " + warning.Message + "\n"
	}
	for _, hint := range hints {
		text += "Hint [" + hint.Code + "]: " + hint.Message + "\n"
	}
	return text
}
