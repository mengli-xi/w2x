package profile

import (
	"fmt"
	"sort"
	"strings"

	"w2x/internal/config/values"
)

// Metadata 是新 profile 命令共有的定位与内容摘要，不含 Session revision。
type Metadata struct {
	Level   string `json:"level"`
	Name    string `json:"name"`
	Profile string `json:"profile"`
	Path    string `json:"path"`
	Digest  string `json:"digest,omitempty"`
}

// Summary 是 profile list 的单个 item。
type Summary struct {
	Metadata
	RuleCount  int `json:"ruleCount"`
	ValueCount int `json:"valueCount"`
}

// MutationData 是 create/remove/save 的回执。
type MutationData struct {
	Metadata
	Changed bool `json:"changed"`
	// Invalid 仅用于 --force 删除损坏内容；此时 digest 不出现。
	Invalid bool `json:"invalid,omitempty"`
}

// ValueItem 是 show 的完整 Value，不保存时间元数据。
type ValueItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Bytes int    `json:"bytes"`
}

// ShowData 是 profile show 的独立 dataVersion 1 形状。
type ShowData struct {
	Metadata
	Rules  []Rule      `json:"rules"`
	Values []ValueItem `json:"values"`
}

// Metadata 返回 canonical 路径和摘要。
func (s Snapshot) Metadata() Metadata {
	return Metadata{s.Ref.Level, s.Ref.Name, s.Ref.String(), s.Path, s.Digest}
}

// Summary 返回列表所需计数，不包含正文。
func (s Snapshot) Summary() Summary {
	return Summary{s.Metadata(), len(s.Content.Rules), len(s.Content.Values)}
}

// Show 按优先级/数组顺序返回规则，按名字返回 Values。
func (s Snapshot) Show() ShowData {
	items := append([]Rule{}, s.Content.Rules...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Priority > items[j].Priority })
	vs := []ValueItem{}
	names := make([]string, 0, len(s.Content.Values))
	for n := range s.Content.Values {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		v := s.Content.Values[n]
		vs = append(vs, ValueItem{n, v, len(v)})
	}
	return ShowData{s.Metadata(), items, vs}
}

// Data 返回文件 mutation 的稳定回执。
func (r Result) Data() MutationData {
	return MutationData{Metadata: r.Metadata(), Changed: r.Changed, Invalid: r.Invalid}
}

// RenderMetadata 用于命令 text，不输出配置正文。
func RenderMetadata(m Metadata) string {
	text := fmt.Sprintf("Profile: %s\nPath: %s\n", m.Profile, m.Path)
	if m.Digest != "" {
		text += fmt.Sprintf("Digest: %s\n", m.Digest)
	}
	return text
}

// RenderShow 返回带优先级和完整 Value 正文的 text。
func RenderShow(d ShowData) string {
	var b strings.Builder
	b.WriteString(RenderMetadata(d.Metadata))
	for _, r := range d.Rules {
		fmt.Fprintf(&b, "Rule: %s\nPriority: %d\nValue:\n%s\n", r.Name, r.Priority, r.Value)
	}
	for _, v := range d.Values {
		fmt.Fprintf(&b, "Value: %s\nBytes: %d\nContent:\n%s\n", v.Name, v.Bytes, v.Value)
	}
	return b.String()
}

// ScopeData 是 rules/values --profile 的定位字段；不含 layer、revision 或时间。
type ScopeData struct {
	Scope   string `json:"scope"`
	Profile string `json:"profile"`
	Path    string `json:"path"`
	Digest  string `json:"digest"`
}

// Scope 返回文件编辑命令的公共投影。
func (s Snapshot) Scope() ScopeData { return ScopeData{"profile", s.Ref.String(), s.Path, s.Digest} }

// RuleItem 是 profile scope 的 list/show item，层由未来注入决定。
type RuleItem struct {
	ScopeData
	Name     string `json:"name"`
	Value    string `json:"value"`
	Priority int    `json:"priority"`
}

// RuleItems 按生效顺序列出纯文件规则。
func (s Snapshot) RuleItems() []RuleItem {
	result := []RuleItem{}
	for _, r := range s.Show().Rules {
		result = append(result, RuleItem{s.Scope(), r.Name, r.Value, r.Priority})
	}
	return result
}

// ValueSummary 不含正文；Digest 是 profile 摘要，ValueDigest 才是单值摘要。
type ValueSummary struct {
	ScopeData
	Name        string `json:"name"`
	Reference   string `json:"reference"`
	Bytes       int    `json:"bytes"`
	ValueDigest string `json:"valueDigest"`
}

// ValueShow 是完整 Value item。
type ValueShow struct {
	ValueSummary
	Value string `json:"value"`
}

// ValueItems 对齐 Values 展示合同，不产生文件中没有的 updatedAt。
func (s Snapshot) ValueItems() []ValueShow {
	result := []ValueShow{}
	for _, v := range s.Show().Values {
		result = append(result, ValueShow{ValueSummary{s.Scope(), v.Name, "{w2x:session:" + v.Name + "}", v.Bytes, values.Digest(v.Value)}, v.Value})
	}
	return result
}

// RulesMutation 是 rules --profile 的回执，Changes 沿用已有计数含义。
type RulesMutation struct {
	ScopeData
	Operation string      `json:"operation"`
	Changed   bool        `json:"changed"`
	RuleCount int         `json:"ruleCount"`
	Changes   RuleChanges `json:"changes"`
}

// RuleChanges 是公开的差异计数，不包含 domain 的 Unchanged。
type RuleChanges struct {
	Added   int `json:"added"`
	Updated int `json:"updated"`
	Removed int `json:"removed"`
}

// RulesData 从 domain mutation 构造文件回执。
func (r RuleEditResult) RulesData(operation string) RulesMutation {
	return RulesMutation{r.Scope(), operation, r.Changed, len(r.Content.Rules), RuleChanges{r.Changes.Added, r.Changes.Updated, r.Changes.Removed}}
}

// ValuesMutation 是 Value 编辑后的摘要；remove 没有 after-state。
type ValuesMutation struct {
	ScopeData
	Operation   string `json:"operation"`
	Changed     bool   `json:"changed"`
	ValueCount  int    `json:"valueCount"`
	Name        string `json:"name"`
	Reference   string `json:"reference"`
	Bytes       int    `json:"bytes,omitempty"`
	ValueDigest string `json:"valueDigest,omitempty"`
}

// ValuesData 生成单值回执，文件摘要始终存在，删除时不伪造单值摘要。
func (r Result) ValuesData(operation, name string) ValuesMutation {
	d := ValuesMutation{ScopeData: r.Scope(), Operation: operation, Changed: r.Changed, ValueCount: len(r.Content.Values), Name: name, Reference: "{w2x:session:" + name + "}"}
	if v, ok := r.Content.Values[name]; ok {
		d.Bytes = len(v)
		d.ValueDigest = values.Digest(v)
	}
	return d
}
