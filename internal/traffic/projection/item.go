package projection

import (
	"encoding/base64"

	"w2x/internal/traffic/capture"
)

// DefaultItemBytes 是单条 traffic data item 的默认字节上限。
//
// 计量对象包含 stream 的 `itemType/traffic` wrapper：Agent 看到的是整条 item，把 wrapper 排除
// 在预算外会让真实输出超出上限。
const DefaultItemBytes = 16 * 1024 * 1024

// Item 是 traffic 结果项的必填字段集合。
//
// Source 由 source 层提供并原样透传：本包不解释 source 形状，也不允许投影改变它。Selected 是
// 本包产出的投影；Completeness 是 capture 与 source 合并后的事实，由调用方决定合并口径。
type Item struct {
	TrafficID      string                  `json:"trafficId"`
	Source         any                     `json:"source"`
	State          capture.State           `json:"state"`
	Completeness   capture.Completeness    `json:"completeness"`
	MetadataIssues []capture.MetadataIssue `json:"metadataIssues,omitempty"`
	Selected       Selected                `json:"selected"`
}

// trafficItemEnvelope 是 stream item 的计量形状。
type trafficItemEnvelope struct {
	ItemType string `json:"itemType"`
	Traffic  Item   `json:"traffic"`
}

// MeasureItem 返回一条 traffic stream item 的 canonical JSON 字节数。
func MeasureItem(item Item) (int, error) {
	return capture.CanonicalJSONBytes(trafficItemEnvelope{ItemType: "traffic", Traffic: item})
}

// BoundItem 在单 item 预算内返回可输出的 traffic item。
//
// 超出预算时降级为只含身份的最小 item：保留 trafficId/source/state/metadataIssues，
// 清空 selected，并在 completeness 上追加 projection-limit。它不能让框架层报
// CLI_ITEM_LIMIT_EXCEEDED——那是 usage 错误，而“字段太多导致装不下”是记录事实的限制，命令仍
// 应成功并让 Agent 知道本条被降级。
//
// 返回的 degraded 为 true 时，调用方必须把该 trafficId 计入 TRAFFIC_PROJECTION_TRUNCATED
// warning 的 affectedCount，不能只降级不报告。
func BoundItem(item Item, itemBytes int) (bounded Item, degraded bool, err error) {
	size, err := MeasureItem(item)
	if err != nil {
		return Item{}, false, err
	}
	if size <= itemBytes {
		return item, false, nil
	}
	bounded = Item{
		TrafficID:      item.TrafficID,
		Source:         item.Source,
		State:          item.State,
		Completeness:   item.Completeness.Add(capture.ReasonProjectionLimit),
		MetadataIssues: item.MetadataIssues,
		Selected:       Selected{},
	}
	return bounded, true, nil
}

// encodeBase64 返回 canonical base64 文本。
func encodeBase64(value []byte) string {
	return base64.StdEncoding.EncodeToString(value)
}
