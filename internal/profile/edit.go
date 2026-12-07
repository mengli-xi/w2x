package profile

import (
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
)

// RuleEditInput 表达一次规则编辑；Apply 保留解析时的 JSON key 顺序。
type RuleEditInput struct {
	Operation string
	Name      string
	Value     string
	Priority  *int
	Apply     rules.Set
	Merge     bool
}

// RuleEditResult 附带现有 Rules domain 的差异计数。
type RuleEditResult struct {
	Result
	Changes rules.Changes
}

// EditRules 复用 Session 的纯 domain 变换，但只在 profile 锁内读改写文件。
func (s *Store) EditRules(ref discovery.Ref, input RuleEditInput) (RuleEditResult, []protocol.Warning, error) {
	var changes rules.Changes
	result, warnings, err := s.change(ref, "edit", func(c Content) (Content, error) {
		current, err := c.RuleSet()
		if err != nil {
			return Content{}, err
		}
		var mutation rules.Mutation
		switch input.Operation {
		case "add":
			p := rules.DefaultPriority
			if input.Priority != nil {
				p = *input.Priority
			}
			mutation, err = rules.AddWithPriority(current, rules.Rule{Name: input.Name, Value: input.Value}, p)
		case "update":
			mutation, err = rules.UpdateWithPriority(current, rules.Rule{Name: input.Name, Value: input.Value}, input.Priority)
		case "remove":
			mutation, err = rules.Remove(current, input.Name)
		case "clear":
			mutation, err = rules.Clear(current)
		case "apply":
			mode := rules.ApplyReplace
			if input.Merge {
				mode = rules.ApplyMerge
			}
			mutation, err = rules.Apply(current, input.Apply, mode)
		default:
			panic("profile: unsupported internal rule operation")
		}
		if err != nil {
			return Content{}, err
		}
		changes = mutation.Changes
		vs, err := c.ValueSet()
		if err != nil {
			return Content{}, err
		}
		return FromSets(mutation.Set, vs), nil
	})
	return RuleEditResult{result, changes}, warnings, err
}

// ValueEditInput 是单 Value 的文件编辑，不携带 Session scope 或引用物化信息。
type ValueEditInput struct {
	Operation string
	Name      string
	Value     string
}

// EditValue 保留 opaque text 与现有 add/update/remove 错误语义，不生成 updatedAt 元数据。
func (s *Store) EditValue(ref discovery.Ref, input ValueEditInput) (Result, []protocol.Warning, error) {
	return s.change(ref, "edit", func(c Content) (Content, error) {
		current, err := c.ValueSet()
		if err != nil {
			return Content{}, err
		}
		source := values.Source{Name: input.Name, Value: input.Value, UpdatedAt: "1970-01-01T00:00:00.000Z"}
		var mutation values.Mutation
		switch input.Operation {
		case "add":
			mutation, err = values.Add(current, source)
		case "update":
			mutation, err = values.Update(current, source)
		case "remove":
			mutation, err = values.Remove(current, input.Name)
		default:
			panic("profile: unsupported internal value operation")
		}
		if err != nil {
			return Content{}, err
		}
		rs, err := c.RuleSet()
		if err != nil {
			return Content{}, err
		}
		return FromSets(rs, mutation.Set), nil
	})
}
