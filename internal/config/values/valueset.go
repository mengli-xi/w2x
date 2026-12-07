// Package values 定义 file-local Value 的纯领域模型：名称文法、正文规范化、canonical 元数据、
// ValueSet 变换、scope-qualified physical key 与容量上限。
//
// 它不读写 Whistle、不渲染 managed list、不检查 Rule 引用是否存在，也不处理 revision/HEAD；
// 这些属于物化与持久化层。Session 与 Record 的隔离通过 Scope 表达，同名 Value 在两种作用域
// 得到不同 physical key。
package values

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"w2x/internal/config"
	"w2x/internal/config/name"
	"w2x/internal/config/origin"
	"w2x/internal/config/text"
)

// Value 是一条 canonical file-local Value。
//
// Value 是 opaque text，不按扩展名解释：`.json` 与 `.txt` 都只做 UTF-8 与换行规范化。Bytes 与
// Digest 是由 canonical value 派生的元数据，不是第二权威内容；两者都用于 list/show 与内容
// 幂等判断。
type Value struct {
	// Origin 是注入来源；自有 Value 为零值。
	Origin origin.Profile `json:"origin,omitzero"`
	// Name 是满足 Rule name 文法的 logical name。
	Name string `json:"name"`
	// Value 是已把 CR 折成 LF 的 canonical 正文。
	Value string `json:"value"`
	// Bytes 是 Value 的 UTF-8 字节数。
	Bytes int `json:"bytes"`
	// Digest 是 Value 的 lowercase SHA-256 hex。
	Digest string `json:"digest"`
	// UpdatedAt 是最近一次内容变化的 canonical UTC 时间戳。
	UpdatedAt string `json:"updatedAt"`
}

// Set 是一个 scope 的 canonical Value 集合。
//
// Values 始终按 logical name 升序且不含重复 name。Session 与 Record 各自持有独立 ValueSet；
// 同名 Value 在两种作用域互不影响。
type Set struct {
	// Values 是按 name 升序排列的 Value。
	Values []Value `json:"values"`
}

// Source 是建立或替换 Value 时的输入。
//
// UpdatedAt 由调用方提供而不是在这里读时钟：domain 必须是纯函数，测试与持久化重放才能得到
// 同一结果。Value 用 string 表示原始正文；文件字节先由调用方转成 string，UTF-8 合法性仍在这里
// 校验，因此两条输入路径不会产生不同 canonical 内容。
type Source struct {
	// Origin 由创建注入或既有 Value 传入，普通用户输入不设置。
	Origin origin.Profile
	// Name 是用户提供的 logical name。
	Name string
	// Value 是原始正文，可包含 CRLF、CR 或 BOM。
	Value string
	// UpdatedAt 是本次内容变化时间，必须是 canonical UTC 时间戳。
	UpdatedAt string
}

// Mutation 是一次 Value mutation 的内容幂等结果。
//
// Changed 为 false 时不推进 ValueSet revision、不重写 Whistle，也不更新 UpdatedAt。
type Mutation struct {
	// Set 是 mutation 后的 canonical 内容。
	Set Set
	// Changed 表示 canonical 内容是否真的发生变化。
	Changed bool
}

// ScopeKind 是 Value 所属的配置作用域。
type ScopeKind string

const (
	// ScopeSession 表示 Session managed list 作用域。
	ScopeSession ScopeKind = "session"
	// ScopeRecord 表示 active Record managed list 作用域。
	ScopeRecord ScopeKind = "record"
)

// Scope 决定 Value physical key 的命名空间。
//
// 字段不导出，调用方只能通过 SessionScope/RecordScope 构造；RecordScope 在构造时校验 Record
// name，因此后续 physical key 生成不会在中途才发现作用域非法。
type Scope struct {
	kind       ScopeKind
	recordName string
}

// SessionScope 返回 Session 作用域。
func SessionScope() Scope {
	return Scope{kind: ScopeSession}
}

// RecordScope 返回一个 Record 作用域。
//
// Record name 必须满足单段路径 grammar 且不是 UUID v4 形状；非法时返回 RECORD_NAME_INVALID。
func RecordScope(recordName string) (Scope, error) {
	if !name.ValidRecordName(recordName) {
		return Scope{}, name.RecordNameInvalidError()
	}
	return Scope{kind: ScopeRecord, recordName: recordName}, nil
}

// Kind 返回作用域类别。
//
// 零值 Scope 返回空串；它只能由未使用构造函数的调用方产生，不是合法作用域。
func (s Scope) Kind() ScopeKind {
	return s.kind
}

// RecordName 返回 Record 作用域的 Record name；Session 作用域返回空串。
func (s Scope) RecordName() string {
	if s.kind != ScopeRecord {
		return ""
	}
	return s.recordName
}

// PhysicalKey 生成写入 Whistle 的 scope-qualified key（不带花括号）。
//
// Session 为 `w2x:session:<name>`，Record 为 `w2x:record:<record-name>:<name>`。logical name
// 与 Record name 都禁止 `:`，所以映射无歧义；`w2x.identity` 永远不进入该命名空间。
func (s Scope) PhysicalKey(valueName string) (string, error) {
	normalized, err := NormalizeName(valueName)
	if err != nil {
		return "", err
	}
	switch s.kind {
	case ScopeSession:
		return "w2x:session:" + normalized, nil
	case ScopeRecord:
		return "w2x:record:" + s.recordName + ":" + normalized, nil
	default:
		// 零值 Scope 不是合法配置状态；不能猜成 Session，否则同名 Value 可能写进错误 list。
		return "", fmt.Errorf("values: value scope is invalid")
	}
}

// Reference 生成 CLI 公开的完整引用，例如 `{w2x:record:login:patch.json}`。
func (s Scope) Reference(valueName string) (string, error) {
	key, err := s.PhysicalKey(valueName)
	if err != nil {
		return "", err
	}
	return "{" + key + "}", nil
}

// NormalizeName 校验 Value logical name。
//
// 它沿用 Rule name grammar，并额外拒绝 `w2x.identity`：后者是 Session ownership proof 的保留
// key，不能同时作为可被规则引用的 Value。
func NormalizeName(valueName string) (string, error) {
	if !name.ValidRuleName(valueName) || valueName == name.ReservedValueName {
		return "", nameInvalidError()
	}
	return valueName, nil
}

// NormalizeInput 解码并规范化 Value 正文。
//
// 只做三件事：拒绝非法 UTF-8（含未配对代理项编码）、把 CRLF/lone CR 折成 LF、拒绝 NUL。
// 空内容与 whitespace-only 都合法；BOM（U+FEFF）属于正文，不剥除；不做 trim 或 Unicode
// normalization。
func NormalizeInput(input string) (string, error) {
	if !utf8.ValidString(input) {
		return "", inputInvalidError(InputReasonInvalidUTF8)
	}
	normalized := text.NormalizeLineEndings(input)
	if strings.ContainsRune(normalized, '\u0000') {
		return "", inputInvalidError(InputReasonNUL)
	}
	return normalized, nil
}

// NewValue 建立一条 canonical Value，并校验单条 valueBytes 上限。
//
// 未传 limits 时使用生产默认值。时间戳必须已经是 canonical UTC 形式，因为 Value 会持久化并
// 直接对外输出；接受任意可解析形状会让同一内容在不同机器上产生不同快照字节。
func NewValue(source Source, limits ...config.Limits) (Value, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Value{}, err
	}
	return newValue(source, configured.Values)
}

// newValue 在已解析的 limits 上建立 Value。
func newValue(source Source, limits config.ValueLimits) (Value, error) {
	if err := source.Origin.Validate(); err != nil {
		return Value{}, err
	}
	normalizedName, err := NormalizeName(source.Name)
	if err != nil {
		return Value{}, err
	}
	normalizedValue, err := NormalizeInput(source.Value)
	if err != nil {
		return Value{}, err
	}
	bytes := len(normalizedValue)
	if bytes > limits.ValueBytes {
		return Value{}, limitError("valueBytes", limits.ValueBytes)
	}
	if !validTimestamp(source.UpdatedAt) {
		// 时间戳不是用户内容，而是调用方（命令或持久化快照）提供的元数据；非法值属于内部
		// 状态错误，不能伪装成 usage error。
		return Value{}, fmt.Errorf("values: updatedAt is not a canonical UTC timestamp")
	}
	return Value{
		Origin:    source.Origin,
		Name:      normalizedName,
		Value:     normalizedValue,
		Bytes:     bytes,
		Digest:    Digest(normalizedValue),
		UpdatedAt: source.UpdatedAt,
	}, nil
}

// NewSet 建立排序、去重的 canonical ValueSet，并校验三项 Values domain 上限。
func NewSet(source []Source, limits ...config.Limits) (Set, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Set{}, err
	}
	return createSet(source, configured.Values)
}

// createSet 在已解析的 limits 上建立 ValueSet。
func createSet(source []Source, limits config.ValueLimits) (Set, error) {
	// 数量上限要在逐条构造之前判断：超限输入不应先为每条 Value 付规范化与 digest 成本。
	if len(source) > limits.ValuesPerScope {
		return Set{}, limitError("valuesPerScope", limits.ValuesPerScope)
	}
	seen := make(map[string]struct{}, len(source))
	items := make([]Value, 0, len(source))
	for _, entry := range source {
		value, err := newValue(entry, limits)
		if err != nil {
			return Set{}, err
		}
		if _, duplicate := seen[value.Name]; duplicate {
			return Set{}, alreadyExistsError(value.Name)
		}
		seen[value.Name] = struct{}{}
		items = append(items, value)
	}
	sort.Slice(items, func(left, right int) bool {
		return items[left].Name < items[right].Name
	})
	contentBytes, err := valueSetContentBytes(items)
	if err != nil {
		return Set{}, err
	}
	if contentBytes > limits.ValueSetBytes {
		return Set{}, limitError("valueSetBytes", limits.ValueSetBytes)
	}
	return Set{Values: items}, nil
}

// Canonicalize 验证既有 canonical ValueSet 并返回副本。
//
// 与 Rules 的 Canonicalize 一样，它不套用当前 limits：历史快照可能大于之后收紧的配置，用当前
// 上限误判会把“曾经合法”的数据当成损坏。它会校验 bytes/digest/updatedAt 确实由 value 派生，
// 避免把被篡改的元数据当成权威。
func Canonicalize(source Set) (Set, error) {
	previousName := ""
	for index, item := range source.Values {
		if err := item.Origin.Validate(); err != nil {
			return Set{}, err
		}
		normalizedName, err := NormalizeName(item.Name)
		if err != nil {
			return Set{}, fmt.Errorf("values: canonical value set item %d has invalid name", index)
		}
		normalizedValue, err := NormalizeInput(item.Value)
		if err != nil {
			return Set{}, fmt.Errorf("values: canonical value set item %d has invalid value", index)
		}
		if normalizedName != item.Name || normalizedValue != item.Value ||
			item.Bytes != len(item.Value) || item.Digest != Digest(item.Value) ||
			!validTimestamp(item.UpdatedAt) {
			return Set{}, fmt.Errorf("values: canonical value set item %d metadata is inconsistent", index)
		}
		if index > 0 && previousName >= item.Name {
			// 严格升序同时挡住重复 name。
			return Set{}, fmt.Errorf("values: canonical value set is not sorted by name")
		}
		previousName = item.Name
	}
	return Set{Values: append([]Value(nil), source.Values...)}, nil
}

// Add 创建不存在的 Value。
//
// name 已存在时返回 VALUE_ALREADY_EXISTS；不把同名同内容伪装成 no-op。
func Add(current Set, source Source, limits ...config.Limits) (Mutation, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	currentSet, err := createSet(sourcesOf(current.Values), configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	next, err := newValue(source, configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	for _, existing := range currentSet.Values {
		if existing.Name == next.Name {
			return Mutation{}, alreadyExistsError(next.Name)
		}
	}
	sources := append(sourcesOf(currentSet.Values), Source{
		Name:      next.Name,
		Value:     next.Value,
		UpdatedAt: next.UpdatedAt,
	})
	valueSet, err := createSet(sources, configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	return Mutation{Set: valueSet, Changed: true}, nil
}

// Update 替换一个已存在的 Value。
//
// 内容相同（规范化后逐字节相等）时返回 changed=false，并保留原 UpdatedAt：更新时间只表示内容
// 变化，不表示命令执行过。
func Update(current Set, source Source, limits ...config.Limits) (Mutation, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	currentSet, err := createSet(sourcesOf(current.Values), configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	normalizedName, err := NormalizeName(source.Name)
	if err != nil {
		return Mutation{}, err
	}
	index := -1
	for position, existing := range currentSet.Values {
		if existing.Name == normalizedName {
			index = position
			break
		}
	}
	if index == -1 {
		return Mutation{}, notFoundError(normalizedName)
	}
	normalizedValue, err := NormalizeInput(source.Value)
	if err != nil {
		return Mutation{}, err
	}
	if currentSet.Values[index].Value == normalizedValue {
		return Mutation{Set: currentSet, Changed: false}, nil
	}
	replacement, err := newValue(Source{
		Origin:    currentSet.Values[index].Origin,
		Name:      normalizedName,
		Value:     normalizedValue,
		UpdatedAt: source.UpdatedAt,
	}, configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	next := append([]Value(nil), currentSet.Values...)
	next[index] = replacement
	sort.Slice(next, func(left, right int) bool {
		return next[left].Name < next[right].Name
	})
	valueSet, err := createSet(sourcesOf(next), configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	return Mutation{Set: valueSet, Changed: true}, nil
}

// Remove 删除一个已存在的 Value。
//
// 不检查残留 Rule 引用：missing reference 继续按 Whistle 原生语义运行。删除不是幂等成功，
// 否则 Agent 无法区分“刚删掉”和“本来就没有”。
func Remove(current Set, valueName string, limits ...config.Limits) (Mutation, error) {
	configured, err := config.Resolve(limits...)
	if err != nil {
		return Mutation{}, err
	}
	currentSet, err := createSet(sourcesOf(current.Values), configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	normalizedName, err := NormalizeName(valueName)
	if err != nil {
		return Mutation{}, err
	}
	found := false
	next := make([]Source, 0, len(currentSet.Values))
	for _, existing := range currentSet.Values {
		if existing.Name == normalizedName {
			found = true
			continue
		}
		next = append(next, Source{Name: existing.Name, Value: existing.Value, UpdatedAt: existing.UpdatedAt, Origin: existing.Origin})
	}
	if !found {
		return Mutation{}, notFoundError(normalizedName)
	}
	valueSet, err := createSet(next, configured.Values)
	if err != nil {
		return Mutation{}, err
	}
	return Mutation{Set: valueSet, Changed: true}, nil
}

// Digest 返回 canonical value UTF-8 bytes 的 lowercase SHA-256 hex。
func Digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// sourcesOf 把 canonical Value 转成重新校验用的 Source。
func sourcesOf(items []Value) []Source {
	sources := make([]Source, 0, len(items))
	for _, item := range items {
		sources = append(sources, Source{Name: item.Name, Value: item.Value, UpdatedAt: item.UpdatedAt, Origin: item.Origin})
	}
	return sources
}

// valueSetContentBytes 是 canonical ValueSet 快照的 deterministic JSON 字节数。
//
// 字段按下列 wireValue 形状编码，只用于容量判断，不作为磁盘格式。
func valueSetContentBytes(items []Value) (int, error) {
	type wireValue struct {
		Origin    origin.Profile `json:"origin,omitzero"`
		Name      string         `json:"name"`
		Value     string         `json:"value"`
		Bytes     int            `json:"bytes"`
		Digest    string         `json:"digest"`
		UpdatedAt string         `json:"updatedAt"`
	}
	wire := make([]wireValue, 0, len(items))
	for _, item := range items {
		wire = append(wire, wireValue{Origin: item.Origin,
			Name:      item.Name,
			Value:     item.Value,
			Bytes:     item.Bytes,
			Digest:    item.Digest,
			UpdatedAt: item.UpdatedAt,
		})
	}
	bytes, err := config.JSONBytes(wire)
	if err != nil {
		return 0, fmt.Errorf("values: encode canonical value set: %w", err)
	}
	return bytes, nil
}

// validTimestamp 要求时间戳恰好是 canonical UTC 毫秒形状。
//
// 接受任意 RFC3339 偏移会让同一内容在不同时区产生不同快照字节；这里要求 UTC `Z` 与固定三位
// 毫秒。
func validTimestamp(value string) bool {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return false
	}
	return parsed.Format("2006-01-02T15:04:05.000Z") == value
}
