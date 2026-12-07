// Package text 渲染 traffic 命令的 text 输出块。
//
// 职责边界：只把已投影的 `selected` 与 metadata issues 渲染成稳定的多行文本。命令自己的
// 头部（Traffic/State/Completeness/Source）由各自命令层拼装，本包不猜 source 形状，也不
// 重新读取 capture。
package text

import (
	"bytes"
	"encoding/json"

	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/projection"
)

// Selected 把每个已选投影渲染成 `field:\n<pretty JSON>` 块。
//
// 顺序固定为投影形状的字段顺序（summary、url、timing、request、response、matchedRules），
// 不随 --select 的书写顺序变化：JSON 对象本身没有顺序语义，固定顺序让快照和 diff 稳定。
// 块内保留空值、重复 header 和正文编码，转义控制字符而不截断证据。
func Selected(selected projection.Selected) []string {
	lines := make([]string, 0, 8)
	appendBlock := func(field string, value any) {
		encoded, ok := encodePretty(value)
		if !ok {
			// Selected 只含字符串/整数/切片，正常不会走到这里；宁可输出 null 也不伪造内容。
			encoded = "null"
		}
		lines = append(lines, field+":\n"+encoded)
	}
	if selected.Summary != nil {
		appendBlock("summary", selected.Summary)
	}
	if selected.URL != nil {
		appendBlock("url", selected.URL)
	}
	if selected.Timing != nil {
		appendBlock("timing", selected.Timing)
	}
	if selected.Request != nil {
		appendBlock("request", selected.Request)
	}
	if selected.Response != nil {
		appendBlock("response", selected.Response)
	}
	if selected.MatchedRules != nil {
		appendBlock("matchedRules", *selected.MatchedRules)
	}
	return lines
}

// MetadataIssues 渲染 metadata 归因行。
//
// 它是 item 诊断而非 selected 字段，因此不受 --select 影响，也不输出原始 metadata 值。
func MetadataIssues(issues []capture.MetadataIssue) []string {
	if len(issues) == 0 {
		return nil
	}
	encoded, err := json.Marshal(issues)
	if err != nil {
		// MetadataIssue 只有两个字符串字段，序列化失败说明内部类型被改坏；不输出伪造的归因。
		return nil
	}
	return []string{"Metadata issues: " + string(encoded)}
}

// encodePretty 返回两空格缩进的 JSON（不转义 HTML）。
//
// 与 JSON 输出路径保持同一份转义策略：text 只是另一种呈现方式，不能改变字段内容。
func encodePretty(value any) (string, bool) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return "", false
	}
	// Encode 总会追加换行，text 块自带行分隔。
	encoded := buffer.Bytes()
	if len(encoded) == 0 {
		return "", false
	}
	return string(bytes.TrimRight(encoded, "\n")), true
}
