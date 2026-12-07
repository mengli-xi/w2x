package definition

import (
	"strings"

	"w2x/internal/config"
	"w2x/internal/config/rules"
	"w2x/internal/protocol"
)

// validateSessionRuleName 只约束新写入的自有规则，不参与历史 reader 或 Record/Profile 校验。
func validateSessionRuleName(name string) error {
	for _, prefix := range []string{"global.", "project."} {
		if strings.HasPrefix(name, prefix) {
			return protocol.NewError(protocol.CategoryUsage, rules.CodeNameInvalid, "Rule name prefix is reserved for injected profiles", protocol.Object{"prefix": prefix, "reasonCode": "PROFILE_PREFIX_RESERVED"})
		}
	}
	return nil
}

// applySessionRules 只替换 Session 自有项；merge 命中注入项时沿用 domain 的保留来源语义。
func applySessionRules(current, input rules.Set, mode rules.ApplyMode, limits config.Limits) (rules.Mutation, error) {
	injected := map[string]bool{}
	own := rules.Set{Rules: []rules.Rule{}, LastSequence: current.LastSequence}
	for _, r := range current.Rules {
		if r.Origin.IsZero() {
			own.Rules = append(own.Rules, r)
		} else {
			injected[r.Name] = true
		}
	}
	for _, r := range input.Rules {
		if mode == rules.ApplyMerge && injected[r.Name] {
			continue
		}
		if err := validateSessionRuleName(r.Name); err != nil {
			return rules.Mutation{}, err
		}
	}
	if mode == rules.ApplyMerge {
		return rules.Apply(current, input, mode, limits)
	}
	replaced, err := rules.Apply(own, input, mode, limits)
	if err != nil {
		return rules.Mutation{}, err
	}
	next := replaced.Set
	for _, r := range current.Rules {
		if !r.Origin.IsZero() {
			next.Rules = append(next.Rules, r)
		}
	}
	// 总容量包含保留项，不能只检查用户输入；changed/counts 只来自自有项的替换。
	next, err = rules.CheckLimits(next, limits)
	if err != nil {
		return rules.Mutation{}, err
	}
	replaced.Set = next
	return replaced, nil
}

// clearSessionRules 保留注入规则的全部内容及高水位；清空自有项后仍可能有非空列表。
func clearSessionRules(current rules.Set, limits config.Limits) (rules.Mutation, error) {
	return applySessionRules(current, rules.Set{Rules: []rules.Rule{}}, rules.ApplyReplace, limits)
}
