// Package rules 定义 RuleSet 的纯领域模型：名称/正文规范化、canonical 排序、apply 输入解析、
// CRUD/merge 语义与内容幂等计数。
//
// 它不创建 revision、不读写文件、不访问 Whistle，也不判断 active Round 或 scope 权限；这些由
// 应用层和持久化层在拿到 Mutation 之后决定。所有函数都是纯变换，失败时整批失败，不留下局部
// 修改。
package rules

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"w2x/internal/config"
	"w2x/internal/config/name"
	"w2x/internal/config/origin"
	"w2x/internal/config/text"
)

// Rule 是一个命名 Whistle DSL block。
//
// value 可以包含多行，作为整体参与 CRUD 与 revision；不存在“只更新其中一行”的操作。Name 与
// Value 都是规范化后的 canonical 内容，用户原文只在输入边界出现。
type Rule struct {
	// Origin 是注入来源；零值为 scope 自有规则，更新保留来源。
	Origin origin.Profile `json:"origin,omitzero"`
	// Name 是满足 Rule name 文法的稳定逻辑 key。
	Name string `json:"name"`
	// Value 是已把 CR 折成 LF 的完整 DSL block。
	Value string `json:"value"`
	// Priority 是层内相对优先级，范围 0–999。
	Priority int `json:"priority"`
	// Sequence 是本次规则实例的写入序号；update 保留，replace 重分配，删除不回收。
	Sequence uint64 `json:"sequence"`
}

// Set 是不带 revision 的 canonical 规则内容。
//
// immutable revision envelope 属于持久化层；这里只负责可比较、可变换的内容，避免 CRUD 无意
// 复制 HEAD 或 lifecycle authority。Rules 按 Name 升序保存以稳定编码；生效顺序由 EffectiveRules 决定。
type Set struct {
	// Rules 是按 name 升序排列的 Rule block。
	Rules []Rule `json:"rules"`
	// LastSequence 是已分配序号的高水位，包括已删除规则；不因 clear/reset 回退。
	LastSequence uint64 `json:"lastSequence"`
}

// ApplyMode 是 `rules apply` 的两种整批语义。
type ApplyMode string

const (
	// ApplyReplace 把输入当作目标 scope 的完整 desired state。
	ApplyReplace ApplyMode = "replace"
	// ApplyMerge 原子 upsert：新增缺失 name、整块覆盖同名 Rule、保留未出现的既有 Rule。
	ApplyMerge ApplyMode = "merge"
)

// Changes 是一次纯 mutation 的内容差异计数。
//
// Added/Updated/Removed 与公开 DTO 的三个计数字段一一对应；Unchanged 只服务内部诊断与测试，
// 不进入 Rules 数据形状。Changed 为 false 时三者必须全为 0，且 Unchanged 等于当前内容条数。
type Changes struct {
	// Added 是新增的 name 数量。
	Added int
	// Updated 是 name 已存在但正文、优先级或写入序号变化的数量。
	Updated int
	// Removed 是被删除的 name 数量。
	Removed int
	// Unchanged 是 name 与完整规则内容都未变化的数量。
	Unchanged int
}

// Mutation 是 RuleSet CRUD/apply 的统一内容幂等结果。
//
// 它不创建 revision、不决定是否访问 Whistle；Changed 为 false 时调用方不得推进 revision。
// Set 始终是 canonical 内容：发生变更时是新内容，无变更时是当前内容。
type Mutation struct {
	// Set 是 mutation 后的 canonical 内容。
	Set Set
	// Changed 表示 canonical 内容是否真的发生变化。
	Changed bool
	// Changes 是逐项计数。
	Changes Changes
}

// NormalizeName 校验 Rule name 的固定文法。
//
// 它不做 lowercase、NFC 或 trim：name 会进入 managed marker 与持久化路径，隐式改写会让用户
// 输入和运行时正文不再一致。
func NormalizeName(ruleName string) (string, error) {
	if !name.ValidRuleName(ruleName) {
		return "", nameInvalidError()
	}
	return ruleName, nil
}

// NormalizeValue 把 Rule value 的行结束符收敛为 LF，并拒绝不可发布的内容。
//
// 首尾空行、行尾空格/Tab、普通注释和其他 Unicode 内容原样保留；规范化后 whitespace-only、
// NUL、非法 UTF-8 或任一行以 `# @w2x:` 开头都返回 RULE_VALUE_INVALID。marker 行会让 Whistle
// 正文无法可靠区分人类内容与 w2x 结构边界，因此必须在任何外部 effect 之前拒绝。
func NormalizeValue(value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", valueInvalidError(ValueReasonInvalidUTF8)
	}
	normalized := text.NormalizeLineEndings(value)
	if text.IsBlank(normalized) {
		return "", valueInvalidError(ValueReasonBlank)
	}
	if strings.ContainsRune(normalized, '\u0000') {
		return "", valueInvalidError(ValueReasonNUL)
	}
	for _, line := range strings.Split(normalized, "\n") {
		if strings.HasPrefix(line, config.ManagedMarkerPrefix) {
			return "", valueInvalidError(ValueReasonManagedMarker)
		}
	}
	return normalized, nil
}

// NewSet 建立排序、去重且内容规范化的 RuleSet，并校验当前 domain limits。
//
// 未传 limits 时使用生产默认值；测试或内部配置只允许注入一个完整 Limits。任一输入非法时
// 整批失败，不保留局部结果。未编号输入赋默认优先级并按名称分配序号；已有 Set 必须用 CheckLimits，
// 不能用此构造函数重建高水位。
func NewSet(source []Rule, limits ...config.Limits) (Set, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Set{}, err
	}
	// 未编号的构造输入沿用历史名称顺序；已编号输入保留其元数据。
	unnumbered := true
	for _, rule := range source {
		if rule.Sequence != 0 {
			unnumbered = false
		}
	}
	if unnumbered {
		upgraded, err := UpgradeLegacy(source)
		if err != nil {
			return Set{}, err
		}
		return CheckLimits(upgraded, configured)
	}
	return CheckLimits(Set{Rules: source, LastSequence: maxSequence(source)}, configured)
}

// Canonicalize 只验证并规范化既有 canonical 内容，不套用当前 limits。
//
// 读取历史 revision 或渲染 read-back 时，历史内容可能大于后来收紧的配置；用当前 limits 误判
// 旧 revision 会把“曾经合法”的数据当成损坏。合法性仍要求 name/value 可规范化且 name 不重复。
func Canonicalize(source Set) (Set, error) {
	canonical, err := canonicalRules(source.Rules)
	if err != nil {
		return Set{}, err
	}
	if source.LastSequence < maxSequence(canonical) {
		return Set{}, fmt.Errorf("rules: sequence exceeds high watermark")
	}
	return Set{Rules: canonical, LastSequence: source.LastSequence}, nil
}

// Add 创建不存在的逻辑 Rule。
//
// name 已存在时返回 RULE_ALREADY_EXISTS，不把同名同内容伪装成幂等成功；这个区分让 Agent 能
// 发现自己拿错了意图（add 与 update）。
func Add(current Set, rule Rule, limits ...config.Limits) (Mutation, error) {
	return AddWithPriority(current, rule, DefaultPriority, limits...)
}

// AddWithPriority 新增指定层内优先级的规则，在当前高水位之后分配序号。
func AddWithPriority(current Set, rule Rule, priority int, limits ...config.Limits) (Mutation, error) {
	if err := ValidatePriority(priority); err != nil {
		return Mutation{}, err
	}
	rule.Priority = priority
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	current, err = CheckLimits(current, configured)
	if err != nil {
		return Mutation{}, err
	}
	currentRules := current.Rules
	normalized, err := normalizeRule(rule)
	if err != nil {
		return Mutation{}, err
	}
	for _, existing := range currentRules {
		if existing.Name == normalized.Name {
			return Mutation{}, alreadyExistsError(normalized.Name)
		}
	}
	sequence, err := allocate(current.LastSequence)
	if err != nil {
		return Mutation{}, err
	}
	normalized.Sequence = sequence
	next := append(append([]Rule(nil), currentRules...), normalized)
	return mutationFrom(current, Set{Rules: next, LastSequence: normalized.Sequence}, configured.Rules)
}

// Update 替换完整多行 Rule block。
//
// name 不存在时返回 RULE_NOT_FOUND，不伪造成功；内容相同时返回 changed=false 且不推进 revision。
func Update(current Set, rule Rule, limits ...config.Limits) (Mutation, error) {
	return UpdateWithPriority(current, rule, nil, limits...)
}

// UpdateWithPriority 更新完整 block；nil 保留优先级，任何更新均保留写入序号，不支持改名。
func UpdateWithPriority(current Set, rule Rule, priority *int, limits ...config.Limits) (Mutation, error) {
	if priority != nil {
		if err := ValidatePriority(*priority); err != nil {
			return Mutation{}, err
		}
	}
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	current, err = CheckLimits(current, configured)
	if err != nil {
		return Mutation{}, err
	}
	currentRules := current.Rules
	normalized, err := normalizeRule(rule)
	if err != nil {
		return Mutation{}, err
	}
	found := false
	next := make([]Rule, 0, len(currentRules))
	for _, existing := range currentRules {
		if existing.Name == normalized.Name {
			found = true
			normalized.Priority = existing.Priority
			normalized.Sequence = existing.Sequence
			normalized.Origin = existing.Origin
			if priority != nil {
				normalized.Priority = *priority
			}
			next = append(next, normalized)
			continue
		}
		next = append(next, existing)
	}
	if !found {
		return Mutation{}, notFoundError(normalized.Name)
	}
	return mutationFrom(current, Set{Rules: next, LastSequence: current.LastSequence}, configured.Rules)
}

// Remove 删除一个已存在的 Rule。
//
// 不存在时返回 RULE_NOT_FOUND；不存在不是幂等成功，否则 Agent 无法区分“删掉了”和“本来就没有”。
func Remove(current Set, ruleName string, limits ...config.Limits) (Mutation, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	current, err = CheckLimits(current, configured)
	if err != nil {
		return Mutation{}, err
	}
	currentRules := current.Rules
	normalized, err := NormalizeName(ruleName)
	if err != nil {
		return Mutation{}, err
	}
	found := false
	next := make([]Rule, 0, len(currentRules))
	for _, existing := range currentRules {
		if existing.Name == normalized {
			found = true
			continue
		}
		next = append(next, existing)
	}
	if !found {
		return Mutation{}, notFoundError(normalized)
	}
	return mutationFrom(current, Set{Rules: next, LastSequence: current.LastSequence}, configured.Rules)
}

// Clear 把 RuleSet 收敛为空集。
//
// 它与 replace apply `{}` 共享终态和内容幂等：scope 已空时 changed=false。
func Clear(current Set, limits ...config.Limits) (Mutation, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	current, err = CheckLimits(current, configured)
	if err != nil {
		return Mutation{}, err
	}
	return mutationFrom(current, Set{Rules: []Rule{}, LastSequence: current.LastSequence}, configured.Rules)
}

// Reset 把当前内容恢复为指定的 Round 起始内容。
//
// 它只做纯内容变换；revision 单调编号、restoredFromRevision 与物化事务由应用层负责。Values
// 不参与 reset。
func Reset(current Set, start Set, limits ...config.Limits) (Mutation, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	current, err = CheckLimits(current, configured)
	if err != nil {
		return Mutation{}, err
	}
	start, err = CheckLimits(start, configured)
	if err != nil {
		return Mutation{}, err
	}
	start.LastSequence = max(current.LastSequence, start.LastSequence)
	return mutationFrom(current, start, configured.Rules)
}

// normalizeRule 规范化单个 Rule。
func normalizeRule(rule Rule) (Rule, error) {
	if err := rule.Origin.Validate(); err != nil {
		return Rule{}, err
	}
	normalizedName, err := NormalizeName(rule.Name)
	if err != nil {
		return Rule{}, err
	}
	if !rule.Origin.IsZero() {
		prefix := rule.Origin.Level + "." + rule.Origin.Name + "."
		if !strings.HasPrefix(normalizedName, prefix) {
			return Rule{}, fmt.Errorf("rules: profile origin does not match label")
		}
		if _, err := NormalizeName(strings.TrimPrefix(normalizedName, prefix)); err != nil {
			return Rule{}, err
		}
	}
	normalizedValue, err := NormalizeValue(rule.Value)
	if err != nil {
		return Rule{}, err
	}
	rule.Name = normalizedName
	rule.Value = normalizedValue
	if err := ValidatePriority(rule.Priority); err != nil {
		return Rule{}, err
	}
	return rule, nil
}

// canonicalRules 规范化全部 Rule、拒绝重复 name 并按 name 升序排序。
func canonicalRules(source []Rule) ([]Rule, error) {
	seen := make(map[string]struct{}, len(source))
	sequences := make(map[uint64]bool, len(source))
	canonical := make([]Rule, 0, len(source))
	for _, rule := range source {
		normalized, err := normalizeRule(rule)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[normalized.Name]; duplicate {
			// 重复 name 意味着同一个逻辑 block 有两个候选内容；JSON apply 的重复 key 在解析
			// 边界已拒绝，这里挡住直接构造 Set 的调用方。
			return nil, applyInvalidError(ApplyReasonDuplicateKey)
		}
		if normalized.Sequence == 0 || sequences[normalized.Sequence] {
			return nil, fmt.Errorf("rules: invalid or duplicate sequence")
		}
		sequences[normalized.Sequence] = true
		seen[normalized.Name] = struct{}{}
		canonical = append(canonical, normalized)
	}
	sort.Slice(canonical, func(left, right int) bool {
		return canonical[left].Name < canonical[right].Name
	})
	return canonical, nil
}

// assertRuleLimits 逐项校验数量、单 value 字节与 canonical RuleSet 字节。
//
// 检查顺序固定为：数量 → 单 value → 整集。先报哪一项只影响诊断，不影响“超限即拒绝”的语义。
func assertRuleLimits(canonical Set, limits config.RuleLimits) error {
	if len(canonical.Rules) > limits.RulesPerScope {
		return limitError("rulesPerScope", limits.RulesPerScope)
	}
	for _, rule := range canonical.Rules {
		if len(rule.Value) > limits.ValueBytes {
			return limitError("valueBytes", limits.ValueBytes)
		}
	}
	bytes, err := ruleSetContentBytes(canonical)
	if err != nil {
		return err
	}
	if bytes > limits.RuleSetBytes {
		return limitError("ruleSetBytes", limits.RuleSetBytes)
	}
	return nil
}

// ruleSetContentBytes 只计用户 name/value 数组的 deterministic JSON 字节数，与旧格式一致。
// 排序与来源元数据由条数上限间接约束，不能让只读迁移把旧合法内容变成不可编辑的超限集合。
func ruleSetContentBytes(canonical Set) (int, error) {
	type content struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	items := make([]content, 0, len(canonical.Rules))
	for _, rule := range canonical.Rules {
		items = append(items, content{Name: rule.Name, Value: rule.Value})
	}
	bytes, err := config.JSONBytes(items)
	if err != nil {
		return 0, fmt.Errorf("rules: encode canonical rule set: %w", err)
	}
	return bytes, nil
}

// mutationFrom 计算 canonical 前后内容的差异并返回内容幂等结果。
//
// 一侧未变化时返回 canonicalCurrent，保证调用方拿到的 Set 与当前内容逐字节一致，而不是另一份
// 等价副本。
func mutationFrom(current Set, next Set, limits config.RuleLimits) (Mutation, error) {
	canonicalNext, err := Canonicalize(next)
	if err != nil {
		return Mutation{}, err
	}
	next = canonicalNext
	if err := assertRuleLimits(next, limits); err != nil {
		return Mutation{}, err
	}
	changes := diffRuleSets(current.Rules, next.Rules)
	changed := changes.Added != 0 || changes.Updated != 0 || changes.Removed != 0 || current.LastSequence != next.LastSequence
	if !changed {
		next = current
	}
	return Mutation{Set: next, Changed: changed, Changes: changes}, nil
}

// diffRuleSets 按 name 比较两份 canonical 内容。
func diffRuleSets(current []Rule, next []Rule) Changes {
	currentByName := make(map[string]Rule, len(current))
	for _, rule := range current {
		currentByName[rule.Name] = rule
	}
	nextByName := make(map[string]Rule, len(next))
	changes := Changes{}
	for _, rule := range next {
		nextByName[rule.Name] = rule
		existing, exists := currentByName[rule.Name]
		switch {
		case !exists:
			changes.Added++
		case existing != rule:
			changes.Updated++
		default:
			changes.Unchanged++
		}
	}
	for _, rule := range current {
		if _, exists := nextByName[rule.Name]; !exists {
			changes.Removed++
		}
	}
	return changes
}
