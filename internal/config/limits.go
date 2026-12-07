// Package config 定义 Rules、Values 等配置域共享的约束：domain 容量上限、managed marker 与
// canonical JSON 字节测量。
//
// 它不负责持久化、Whistle 物化或命令参数解析。哪些检查在本地 commit 前发生、哪些留给外部
// effect 边界，由调用方决定；本包只保证这些基础约束在进程内只有一份定义。
package config

import (
	"w2x/internal/protocol"
)

const (
	// ProfileFileBytes 约束 profile 读写的完整 JSON 文件字节（含转义及空白）。
	ProfileFileBytes = 4 * 1024 * 1024

	// ManagedMarkerPrefix 是 managed list 中 w2x 结构性 marker 的固定前缀。
	//
	// Rule value 中任何一行以它开头都会与 renderer 自己的边界混淆，因此属于保留前缀；普通 Whistle
	// 注释仍然可以作为 Rule 内容。
	ManagedMarkerPrefix = "# @w2x:"

	defaultRuleApplyFileBytes = 2 * 1024 * 1024
	defaultRuleValueBytes     = 64 * 1024
	defaultRulesPerScope      = 256
	defaultRuleSetBytes       = 1024 * 1024
	defaultValueBytes         = 512 * 1024
	defaultValuesPerScope     = 64
	defaultValueSetBytes      = 1024 * 1024
)

// RuleLimits 是 Rules domain 的四项容量上限。
//
// applyFileBytes 只约束 apply 输入文件本身；其余三项约束 canonical RuleSet。它们必须在创建
// revision 或访问 Whistle 之前校验，超限时不能截断、拆批或保留局部修改。
type RuleLimits struct {
	// ApplyFileBytes 是 `rules apply` 输入文件的字节上限。
	ApplyFileBytes int
	// ValueBytes 是单个规范化后 Rule value 的 UTF-8 字节上限。
	ValueBytes int
	// RulesPerScope 是单个 RuleSet 的 Rule 数量上限。
	RulesPerScope int
	// RuleSetBytes 是 canonical RuleSet 内容 JSON 的字节上限。
	RuleSetBytes int
}

// ValueLimits 是 Values domain 的三项容量上限。
type ValueLimits struct {
	// ValueBytes 是单个规范化后 Value 的 UTF-8 字节上限。
	ValueBytes int
	// ValuesPerScope 是单个 ValueSet 的条目数量上限。
	ValuesPerScope int
	// ValueSetBytes 是 canonical ValueSet 快照 JSON 的字节上限。
	ValueSetBytes int
}

// Limits 是一组纯 domain 配置。
//
// 它只包含检查点 2 的 Rules/Values 部分；Record/Round 的容量上限属于后续包，避免在这里提前
// 固化尚未实现的配置面。
type Limits struct {
	// Rules 是 RuleSet 的容量上限。
	Rules RuleLimits
	// Values 是 ValueSet 的容量上限。
	Values ValueLimits
}

// DefaultLimits 返回生产默认 domain limits。
//
// 固定默认值：apply 2MiB、Rule value 64KiB、每 scope 256
// rules、RuleSet 1MiB；单 Value 512KiB、每 scope 64 项、ValueSet 1MiB。上限不是业务建议值，
// 而是“超过就无法安全表达”的硬边界。
func DefaultLimits() Limits {
	return Limits{
		Rules: RuleLimits{
			ApplyFileBytes: defaultRuleApplyFileBytes,
			ValueBytes:     defaultRuleValueBytes,
			RulesPerScope:  defaultRulesPerScope,
			RuleSetBytes:   defaultRuleSetBytes,
		},
		Values: ValueLimits{
			ValueBytes:     defaultValueBytes,
			ValuesPerScope: defaultValuesPerScope,
			ValueSetBytes:  defaultValueSetBytes,
		},
	}
}

// Resolve 取得本次操作使用的 limits：未注入时用生产默认值，注入时只接受一个完整配置。
//
// 只允许一个 override，多于一个说明装配代码有误；静默取第一个会让“测试注入被忽略”这类问题
// 只在别处表现为容量行为异常。零值配置同样 fail closed：调用方忘记填字段时不能退化成无上限。
func Resolve(overrides ...Limits) (Limits, error) {
	if len(overrides) > 1 {
		return Limits{}, limitsInvalid("limits", "multiple-overrides")
	}
	limits := DefaultLimits()
	if len(overrides) == 1 {
		limits = overrides[0]
	}
	if err := limits.Validate(); err != nil {
		return Limits{}, err
	}
	return limits, nil
}

// Validate 校验 domain limits 自身是否可用。
//
// 除正值外还检查三条大小关系：apply 文件必须容得下完整 RuleSet，RuleSet 必须容得下单个 value，
// ValueSet 必须容得下单个 Value。违反这些关系时，一个“合法”的单项输入也会必然产生无法发布的
// canonical 内容，属于配置错误而不是用户输入错误。
func (l Limits) Validate() error {
	positive := []struct {
		field string
		value int
	}{
		{"rules.applyFileBytes", l.Rules.ApplyFileBytes},
		{"rules.valueBytes", l.Rules.ValueBytes},
		{"rules.rulesPerScope", l.Rules.RulesPerScope},
		{"rules.ruleSetBytes", l.Rules.RuleSetBytes},
		{"values.valueBytes", l.Values.ValueBytes},
		{"values.valuesPerScope", l.Values.ValuesPerScope},
		{"values.valueSetBytes", l.Values.ValueSetBytes},
	}
	for _, item := range positive {
		if item.value <= 0 {
			return limitsInvalid(item.field, "not-positive")
		}
	}
	crossConstraints := []struct {
		field      string
		value      int
		dependency string
		minimum    int
	}{
		{"rules.applyFileBytes", l.Rules.ApplyFileBytes, "rules.ruleSetBytes", l.Rules.RuleSetBytes},
		{"rules.ruleSetBytes", l.Rules.RuleSetBytes, "rules.valueBytes", l.Rules.ValueBytes},
		{"values.valueSetBytes", l.Values.ValueSetBytes, "values.valueBytes", l.Values.ValueBytes},
	}
	for _, item := range crossConstraints {
		if item.value < item.minimum {
			return protocol.NewError(protocol.CategoryInternal, "W2X_LIMITS_INVALID",
				"Internal limits configuration is invalid", protocol.Object{
					"field":      item.field,
					"reason":     "cross-constraint",
					"dependency": item.dependency,
				})
		}
	}
	return nil
}

// limitsInvalid 构造内部 limits 配置错误。
//
// 它不是用户输入错误：details 只公开字段路径与稳定 reason，不回显整份配置。
func limitsInvalid(field, reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryInternal, "W2X_LIMITS_INVALID",
		"Internal limits configuration is invalid", protocol.Object{
			"field":  field,
			"reason": reason,
		})
}
