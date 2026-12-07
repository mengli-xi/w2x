// Package profile 实现 Session 外的 Rules/Values 配置文件、串行编辑和内容摘要。
// 不访问 Whistle，不执行注入；数组位置只在转换到 Rules domain 时临时映射为 sequence。
package profile

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"unicode/utf8"

	"w2x/internal/config"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// Rule 是文件中的规则；数组位置就是写入顺序，不保存 domain sequence。
type Rule struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Priority int    `json:"priority"`
}

// Content 是 schemaVersion 1 的规范内容；Values 不携带时间或来源。
type Content struct {
	SchemaVersion int               `json:"schemaVersion"`
	Rules         []Rule            `json:"rules"`
	Values        map[string]string `json:"values"`
}

// Empty 返回可直接编码的空 profile，集合不使用 null。
func Empty() Content { return Content{1, []Rule{}, map[string]string{}} }

// ValidatePrefix 在写入前保证未来注入的完整名称不超过 Rule name 上限。
func ValidatePrefix(ref discovery.Ref, n string) error {
	prefix := ref.Level + "." + ref.Name + "."
	if len(prefix)+len(n) > 64 {
		return protocol.NewError(protocol.CategoryUsage, "RULE_NAME_INVALID", "Profile rule name exceeds the injected name limit", protocol.Object{"prefix": prefix, "maxLength": 64 - len(prefix), "level": ref.Level, "name": ref.Name})
	}
	return nil
}

// RuleSet 保持数组顺序为 sequence，随后交给现有 domain 校验/限额。
func (c Content) RuleSet() (rules.Set, error) {
	items := make([]rules.Rule, 0, len(c.Rules))
	for i, r := range c.Rules {
		items = append(items, rules.Rule{Name: r.Name, Value: r.Value, Priority: r.Priority, Sequence: uint64(i + 1)})
	}
	return rules.CheckLimits(rules.Set{Rules: items, LastSequence: uint64(len(items))})
}

// ValueSet 借用 domain 的规范化和限额；固定时间仅为适配 domain，不进入文件或公开输出。
func (c Content) ValueSet() (values.Set, error) {
	sources := make([]values.Source, 0, len(c.Values))
	for n, v := range c.Values {
		sources = append(sources, values.Source{Name: n, Value: v, UpdatedAt: "1970-01-01T00:00:00.000Z"})
	}
	return values.NewSet(sources)
}

// FromSets 去掉 domain 元数据，按写入序号而不是优先级排列文件数组。
func FromSets(rs rules.Set, vs values.Set) Content {
	c := Empty()
	items := append([]rules.Rule(nil), rs.Rules...)
	sort.Slice(items, func(i, j int) bool { return items[i].Sequence < items[j].Sequence })
	for _, r := range items {
		c.Rules = append(c.Rules, Rule{r.Name, r.Value, r.Priority})
	}
	for _, v := range vs.Values {
		c.Values[v.Name] = v.Value
	}
	return c
}

// Normalize 是读写边界的统一验证，拒绝未知版本及超长前缀；读取者将错误包成损坏文件。
func Normalize(c Content, ref discovery.Ref) (Content, error) {
	if c.SchemaVersion != 1 || c.Rules == nil || c.Values == nil {
		return Content{}, fmt.Errorf("profile: invalid required fields")
	}
	for _, r := range c.Rules {
		if err := ValidatePrefix(ref, r.Name); err != nil {
			return Content{}, err
		}
	}
	rs, err := c.RuleSet()
	if err != nil {
		return Content{}, err
	}
	vs, err := c.ValueSet()
	if err != nil {
		return Content{}, err
	}
	return FromSets(rs, vs), nil
}

// Encode 返回稳定文件字节（json.Marshal 的转义、末尾 LF）及无末尾 LF 的 canonical 内容摘要。
// 文件字节与 domain JSON 的计量不同，必须额外检查，保证自己写出的文件一定读得回来。
func Encode(c Content) ([]byte, string, error) {
	b, digest, err := canonical(c)
	if err != nil {
		return nil, "", err
	}
	if len(b)+1 > config.ProfileFileBytes {
		return nil, "", protocol.NewError(protocol.CategoryUsage, "RULE_LIMIT_EXCEEDED", "Profile file exceeds the size limit", protocol.Object{"limit": "profileFileBytes", "maximum": config.ProfileFileBytes})
	}
	return append(b, '\n'), digest, nil
}

// canonical 不检查文件输出上限：reader 按原始文件字节限额，摘要不能受原始 JSON 转义风格影响。
func canonical(c Content) ([]byte, string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, "", err
	}
	return b, values.Digest(string(b)), nil
}

// Decode 在 encoding/json 会替换非法字符之前验证原始 UTF-8 与转义 surrogate，随后严格解码。
func Decode(b []byte, ref discovery.Ref) (Content, error) {
	if !utf8.Valid(b) {
		return Content{}, fmt.Errorf("profile: invalid UTF-8")
	}
	if err := checkSurrogates(b); err != nil {
		return Content{}, err
	}
	type wireRule struct {
		Name     *string         `json:"name"`
		Value    *string         `json:"value"`
		Priority json.RawMessage `json:"priority"`
	}
	var wire struct {
		SchemaVersion int                        `json:"schemaVersion"`
		Rules         []wireRule                 `json:"rules"`
		Values        map[string]json.RawMessage `json:"values"`
	}
	if err := storage.DecodeVersionedJSON(b, &wire, 1); err != nil {
		return Content{}, err
	}
	if wire.Rules == nil || wire.Values == nil {
		return Content{}, fmt.Errorf("profile: missing collections")
	}
	c := Empty()
	for _, r := range wire.Rules {
		if r.Name == nil || r.Value == nil {
			return Content{}, fmt.Errorf("profile: missing rule field")
		}
		p := rules.DefaultPriority
		if r.Priority != nil {
			if string(r.Priority) == "null" {
				return Content{}, fmt.Errorf("profile: null priority")
			}
			if err := json.Unmarshal(r.Priority, &p); err != nil {
				return Content{}, err
			}
		}
		c.Rules = append(c.Rules, Rule{*r.Name, *r.Value, p})
	}
	for n, raw := range wire.Values {
		var v string
		if string(raw) == "null" {
			return Content{}, fmt.Errorf("profile: null value")
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			return Content{}, err
		}
		c.Values[n] = v
	}
	return Normalize(c, ref)
}

// checkSurrogates 只检查 JSON escape 中的代理项配对；完整 JSON 文法由严格 decoder 验证。
func checkSurrogates(b []byte) error {
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		i++
		if i >= len(b) || b[i] != 'u' {
			continue
		}
		if i+4 >= len(b) {
			continue
		}
		n, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
		if err != nil {
			continue
		}
		i += 4
		if n >= 0xdc00 && n <= 0xdfff {
			return fmt.Errorf("profile: unpaired surrogate")
		}
		if n < 0xd800 || n > 0xdbff {
			continue
		}
		if i+6 >= len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
			return fmt.Errorf("profile: unpaired surrogate")
		}
		low, err := strconv.ParseUint(string(b[i+3:i+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return fmt.Errorf("profile: unpaired surrogate")
		}
		i += 6
	}
	return nil
}

// Merge 合并名字：同名覆盖但保留原位置，新规则按输入写入顺序追加；Values 按 key 覆盖。
func Merge(current, incoming Content) Content {
	next := Empty()
	next.Rules = append(next.Rules, current.Rules...)
	index := map[string]int{}
	for i, r := range next.Rules {
		index[r.Name] = i
	}
	for _, r := range incoming.Rules {
		if i, ok := index[r.Name]; ok {
			next.Rules[i] = r
		} else {
			index[r.Name] = len(next.Rules)
			next.Rules = append(next.Rules, r)
		}
	}
	for n, v := range current.Values {
		next.Values[n] = v
	}
	for n, v := range incoming.Values {
		next.Values[n] = v
	}
	return next
}
