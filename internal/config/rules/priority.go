package rules

import (
	"fmt"
	"math"
	"sort"

	"w2x/internal/config"
	"w2x/internal/protocol"
)

// DefaultPriority 是未指定优先级时的层内默认值。
const DefaultPriority = 500

// Layer 表示参与排序的规则来源层；Record 是独立列表，不与 Session 混排。
type Layer string

const (
	// LayerSession 是 Session 自有规则层，排序区间 3000–3999。
	LayerSession Layer = "session"
	// LayerRecord 是 Record 独立列表层，排序值即相对优先级。
	LayerRecord Layer = "record"
	// LayerProfile 是所有显式具名 profile 共用的 2000–2999 层。
	LayerProfile Layer = "profile"
	// LayerProjectDefault 是自动项目默认层，区间 1000–1999。
	LayerProjectDefault Layer = "project-default"
	// LayerGlobalDefault 是自动全局默认层，区间 0–999。
	LayerGlobalDefault Layer = "global-default"
)

// EffectivePriority 把层与相对优先级合成排序值；新增来源层时只扩展这里。
func (layer Layer) EffectivePriority(priority int) int {
	switch layer {
	case LayerSession:
		return 3000 + priority
	case LayerProfile:
		return 2000 + priority
	case LayerProjectDefault:
		return 1000 + priority
	case LayerGlobalDefault, LayerRecord:
		return priority
	default:
		panic("rules: unknown layer")
	}
}

// EffectiveRules 返回生效顺序的副本：层偏移加优先级降序，同排序值写入序号升序。
// 调用方必须先取得 canonical Set；函数不修改权威内容。
func EffectiveRules(set Set, layer Layer) []Rule {
	result := append([]Rule(nil), set.Rules...)
	sort.Slice(result, func(i, j int) bool {
		return Precedes(result[i], layer, result[j], layer)
	})
	return result
}

// ValidatePriority 在输入边界拒绝超出层内区间的整数。
func ValidatePriority(priority int) error {
	if priority < 0 || priority > 999 {
		return protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid,
			"Rule priority must be an integer from 0 to 999", protocol.Object{"argument": "priority"})
	}
	return nil
}

// CheckLimits 校验完整 canonical Set（含高水位），不丢弃已删除规则的序号义务。
func CheckLimits(set Set, limits ...config.Limits) (Set, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Set{}, err
	}
	canonical, err := Canonicalize(set)
	if err != nil {
		return Set{}, err
	}
	if err := assertRuleLimits(canonical, configured.Rules); err != nil {
		return Set{}, err
	}
	return canonical, nil
}

// maxSequence 只用于构造或迁移初始集合，不能据此重建已有集合的高水位。
func maxSequence(items []Rule) uint64 {
	var result uint64
	for _, rule := range items {
		result = max(result, rule.Sequence)
	}
	return result
}

// allocate 在溢出前失败，绝不回收或重复分配历史序号。
func allocate(last uint64) (uint64, error) {
	if last == math.MaxUint64 {
		return 0, fmt.Errorf("rules: write sequence exhausted")
	}
	return last + 1, nil
}

// UpgradeLegacy 将旧的未编号规则按名称顺序升级为默认优先级，只用于历史 reader 和初始构造。
// 不套用当前容量上限：历史合法 revision 不能因新版收紧 limits 被判成损坏。
func UpgradeLegacy(source []Rule) (Set, error) {
	items := append([]Rule(nil), source...)
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	for i := range items {
		items[i].Priority = DefaultPriority
		items[i].Sequence = uint64(i + 1)
	}
	return Canonicalize(Set{Rules: items, LastSequence: uint64(len(items))})
}

// Precedes 比较两条规则的真实来源层；自有项使用调用方的 scope 层，不按名称决定优先级。
func Precedes(left Rule, leftLayer Layer, right Rule, rightLayer Layer) bool {
	a, b := left.Layer(leftLayer).EffectivePriority(left.Priority), right.Layer(rightLayer).EffectivePriority(right.Priority)
	if a != b {
		return a > b
	}
	return left.Sequence < right.Sequence
}

// Layer 返回规则的真实排序层；自有规则使用所属 scope 的层。
func (r Rule) Layer(scope Layer) Layer {
	if !r.Origin.IsZero() {
		return Layer(r.Origin.Layer)
	}
	return scope
}
