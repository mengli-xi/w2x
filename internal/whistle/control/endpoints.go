package control

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

const (
	// ManagedSessionListName 是 Session managed list 的固定规则名。
	ManagedSessionListName = "w2x-session-managed"
	// HTTPSInterceptBaseline 是托管 storage 不选 Whistle Default 规则时必须写入的 runtime 基线。
	HTTPSInterceptBaseline = "* enable://intercept\n"
)

// ServerInfo 是 /cgi-bin/server-info 的最小字段集。
type ServerInfo struct {
	// Version 是 Whistle 版本。
	Version string
	// PID 是 control API 报告的主进程 PID。
	PID int
	// Port 是实际监听端口。
	Port int
	// BindHost 是实际 bind 地址（bip）。
	BindHost string
}

// Status 是 /cgi-bin/status 的最小字段集。
type Status struct {
	// Version 是 Whistle 版本。
	Version string
	// Storage 是 encoded logical storage（Whistle 自己 encodeURIComponent 过）。
	Storage string
}

// PluginEntry 是 plugin registry 中一条已发现的 plugin。
type PluginEntry struct {
	// Protocol 是去掉末尾冒号的 registry key。
	Protocol string
	// ModuleName 是实际包名。
	ModuleName string
	// Version 是包版本。
	Version string
	// Path 是本地安装路径，只用于内部 state，不进入 public DTO。
	Path string
}

// Capabilities 是握手需要的 get-data 字段。
type Capabilities struct {
	InterceptHttpsConnects bool
	AllowMultipleChoice    bool
	DisabledAllRules       bool
	DisabledAllPlugins     bool
	// DisabledPlugins 是从独立 map 归一化的 per-protocol disabled 状态。
	DisabledPlugins map[string]bool
	// MultiEnv 只在字段出现时非 nil；缺失与 false 都表示未启用。
	MultiEnv *bool
	// Plugins 按 protocol 升序排列。
	Plugins []PluginEntry
}

// RepairKind 是允许的一次性 capability 修正动作。
type RepairKind string

const (
	RepairHTTPSIntercept RepairKind = "enable-https-capture"
	RepairMultipleChoice RepairKind = "enable-multiple-choice"
	RepairRules          RepairKind = "enable-rules"
	RepairGlobalPlugins  RepairKind = "enable-global-plugins"
	RepairEnabledPlugin  RepairKind = "enable-plugin"
)

// Repair 是一次 capability mutation 的描述；EnabledPlugin 使用 Protocol。
type Repair struct {
	// Kind 是修正动作。
	Kind RepairKind
	// Protocol 只在 Kind 为 RepairEnabledPlugin 时使用。
	Protocol string
}

// BaselineSnapshot 是 managed list 的正文与 selected 状态。
type BaselineSnapshot struct {
	// Value 是 list2 里的规则正文；Present 为 false 时无意义。
	Value string
	// Present 表示 list2 里存在该 named list。
	Present bool
	// Selected 表示 /rules/list 中该规则 selected=true。
	Selected bool
}

// ServerInfo 读取 /cgi-bin/server-info。
func (c *Client) ServerInfo(ctx context.Context) (ServerInfo, *Failure) {
	data, failure := c.request(ctx, "GET", "/cgi-bin/server-info", nil)
	if failure != nil {
		return ServerInfo{}, failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return ServerInfo{}, failure
	}
	server, ok := objectValue(root, "server")
	if code, _ := integerValue(root, "ec"); !ok || code != 0 {
		return ServerInfo{}, incompatible("SERVER_INFO_SHAPE_INVALID")
	}
	pid, okPID := positiveInteger(server["pid"])
	port, okPort := positiveInteger(server["port"])
	version, okVersion := nonEmptyString(server["version"])
	bindHost, okHost := nonEmptyString(server["bip"])
	if !okPID || !okPort || !okVersion || !okHost {
		return ServerInfo{}, incompatible("SERVER_INFO_SHAPE_INVALID")
	}
	return ServerInfo{Version: version, PID: pid, Port: port, BindHost: bindHost}, nil
}

// Status 读取 /cgi-bin/status；storage 是 encoded 值。
func (c *Client) Status(ctx context.Context) (Status, *Failure) {
	data, failure := c.request(ctx, "GET", "/cgi-bin/status", nil)
	if failure != nil {
		return Status{}, failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return Status{}, failure
	}
	storage, okStorage := stringValue(root["storage"])
	version, okVersion := nonEmptyString(root["version"])
	name, okName := stringValue(root["name"])
	if !okStorage || !okVersion || !okName || name != "whistle" {
		return Status{}, incompatible("STATUS_SHAPE_INVALID")
	}
	return Status{Version: version, Storage: storage}, nil
}

// IdentityValue 读取一个 Whistle Value。
//
// 第二个返回值表示字段是否存在；存在但非字符串是 incompatible，不会折叠成空值。
func (c *Client) IdentityValue(ctx context.Context, key string) (string, bool, *Failure) {
	query := url.Values{"key": []string{key}}
	data, failure := c.request(ctx, "GET", "/cgi-bin/values/value?"+query.Encode(), nil)
	if failure != nil {
		return "", false, failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return "", false, failure
	}
	raw, present := root["value"]
	if !present || raw == nil {
		return "", false, nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", false, incompatible("IDENTITY_SHAPE_INVALID")
	}
	return value, true, nil
}

// Capabilities 读取 /cgi-bin/get-data 的 capability 字段。
//
// 只取 count=1 且带 startSvrLogTime=-3，避免把最近请求正文带回；additive 字段忽略，required
// 字段缺失或类型不符都返回 incompatible。
func (c *Client) Capabilities(ctx context.Context) (Capabilities, *Failure) {
	data, failure := c.request(ctx, "GET", "/cgi-bin/get-data?startTime=-1&startSvrLogTime=-3&count=1", nil)
	if failure != nil {
		return Capabilities{}, failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return Capabilities{}, failure
	}
	if code, ok := integerValue(root, "ec"); !ok || code != 0 {
		return Capabilities{}, incompatible("GET_DATA_SHAPE_INVALID")
	}
	server, okServer := objectValue(root, "server")
	disabledRaw, okDisabled := objectValue(root, "disabledPlugins")
	pluginsRaw, okPlugins := objectValue(root, "plugins")
	if !okServer || !okDisabled || !okPlugins {
		return Capabilities{}, incompatible("GET_DATA_SHAPE_INVALID")
	}
	multiEnv, hasMultiEnv := server["multiEnv"]
	if hasMultiEnv {
		if _, ok := multiEnv.(bool); !ok {
			return Capabilities{}, incompatible("GET_DATA_MULTI_ENV_INVALID")
		}
	}
	intercept, okIntercept := boolValue(root["interceptHttpsConnects"])
	multiple, okMultiple := boolValue(root["allowMultipleChoice"])
	disabledRules, okRules := boolValue(root["disabledAllRules"])
	disabledPluginsAll, okAll := boolValue(root["disabledAllPlugins"])
	if !okIntercept || !okMultiple || !okRules || !okAll {
		return Capabilities{}, incompatible("GET_DATA_CAPABILITY_INVALID")
	}
	disabledPlugins, ok := normalizeDisabledPlugins(disabledRaw)
	if !ok {
		return Capabilities{}, incompatible("GET_DATA_DISABLED_PLUGINS_INVALID")
	}
	capabilities := Capabilities{
		InterceptHttpsConnects: intercept,
		AllowMultipleChoice:    multiple,
		DisabledAllRules:       disabledRules,
		DisabledAllPlugins:     disabledPluginsAll,
		DisabledPlugins:        disabledPlugins,
		Plugins:                normalizePluginRegistry(pluginsRaw),
	}
	if hasMultiEnv {
		value := multiEnv.(bool)
		capabilities.MultiEnv = &value
	}
	return capabilities, nil
}

// RepairCapability 发送一次 capability mutation 并只校验 Whistle ack。
//
// ack 合法不代表效果生效；调用方必须在之后重新读取 capability，不能把 ec:0 当成 ready。
func (c *Client) RepairCapability(ctx context.Context, repair Repair) *Failure {
	path, form, failure := repairRequest(repair)
	if failure != nil {
		return failure
	}
	data, failure := c.request(ctx, "POST", path, form)
	if failure != nil {
		return failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return failure
	}
	if code, ok := integerValue(root, "ec"); !ok || code != 0 {
		return incompatible("MUTATION_ACK_INVALID")
	}
	return nil
}

// ReadManagedList 读取单个 managed list 的正文与 selected 状态。
func (c *Client) ReadManagedList(ctx context.Context, name string) (BaselineSnapshot, *Failure) {
	snapshot, failure := c.readList2(ctx)
	if failure != nil {
		return BaselineSnapshot{}, failure
	}
	selected, failure := c.readSelectedLists(ctx)
	if failure != nil {
		return BaselineSnapshot{}, failure
	}
	value, present := snapshot.bodies[name]
	return BaselineSnapshot{Value: value, Present: present, Selected: selected[name]}, nil
}

// EnsureManagedList 写入并 read-back 固定 named list。
//
// 已经匹配时不产生写请求；否则固定执行 add→select→两种 read-back，绝不触碰 Default 或其他
// named list。返回的快照可能仍不匹配，调用方必须自行断言。
func (c *Client) EnsureManagedList(ctx context.Context, name, value string) (BaselineSnapshot, *Failure) {
	snapshot, failure := c.ReadManagedList(ctx, name)
	if failure != nil {
		return BaselineSnapshot{}, failure
	}
	if snapshot.Present && snapshot.Value == value && snapshot.Selected {
		return snapshot, nil
	}
	form := url.Values{"name": []string{name}, "value": []string{value}}
	if failure := c.postAck(ctx, "/cgi-bin/rules/add", form); failure != nil {
		return BaselineSnapshot{}, failure
	}
	ackData, failure := c.request(ctx, "POST", "/cgi-bin/rules/select", form)
	if failure != nil {
		return BaselineSnapshot{}, failure
	}
	ack, failure := decodeObject(ackData)
	if failure != nil {
		return BaselineSnapshot{}, failure
	}
	if code, ok := integerValue(ack, "ec"); !ok || code != 0 {
		return BaselineSnapshot{}, incompatible("MUTATION_ACK_INVALID")
	}
	selected, ok := stringList(ack["list"])
	if !ok || !contains(selected, name) {
		return BaselineSnapshot{}, incompatible("MUTATION_ACK_INVALID")
	}
	return c.ReadManagedList(ctx, name)
}

// readList2 读取 /cgi-bin/rules/list2 的正文与顺序。
//
// "" 是 list ordering；fresh storage 允许 Default 省略正文，其他每个 listed name 都必须是
// string body。重复 name 是非法的。managed list 正文可能接近 3 MiB，因此这里用
// MaxListResponseBytes 而不是通用的 1 MiB 上限。
func (c *Client) readList2(ctx context.Context) (list2Snapshot, *Failure) {
	data, failure := c.requestWithLimit(ctx, "GET", "/cgi-bin/rules/list2", nil, MaxListResponseBytes)
	if failure != nil {
		return list2Snapshot{}, failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return list2Snapshot{}, failure
	}
	names, ok := stringList(root[""])
	if !ok {
		return list2Snapshot{}, incompatible("RULES_LIST2_SHAPE_INVALID")
	}
	bodies := make(map[string]string, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, duplicate := seen[name]; duplicate {
			return list2Snapshot{}, incompatible("RULES_LIST2_SHAPE_INVALID")
		}
		seen[name] = struct{}{}
		raw, present := root[name]
		if !present {
			if name == DefaultListName {
				continue
			}
			return list2Snapshot{}, incompatible("RULES_LIST2_SHAPE_INVALID")
		}
		text, ok := raw.(string)
		if !ok {
			return list2Snapshot{}, incompatible("RULES_LIST2_SHAPE_INVALID")
		}
		bodies[name] = text
	}
	return list2Snapshot{order: names, bodies: bodies}, nil
}

// readSelectedLists 读取 /cgi-bin/rules/list 的 selected 状态。
func (c *Client) readSelectedLists(ctx context.Context) (map[string]bool, *Failure) {
	detail, failure := c.readRulesDetail(ctx)
	if failure != nil {
		return nil, failure
	}
	return detail.selected, nil
}

// readRulesDetail 读取 /cgi-bin/rules/list 中 managed list 相关的全部事实。
//
// 2.10.9 rules/index.js 的响应是 `{ec, enabledCount, defaultRulesIsDisabled, defaultRules,
// allowMultipleChoice, backRulesFirst, list:[{name, data, selected}]}`。list 数组按 filesOrder，因此既能
// 提供 selected 位，也能与 list2 做交叉校验。backRulesFirst/allowMultipleChoice 直接来自 Whistle
// property，未设置时 key 会被 JSON.stringify 省略，缺省按 false 处理（与 Whistle 的布尔判定一致）。
func (c *Client) readRulesDetail(ctx context.Context) (rulesDetail, *Failure) {
	data, failure := c.requestWithLimit(ctx, "GET", "/cgi-bin/rules/list", nil, MaxListResponseBytes)
	if failure != nil {
		return rulesDetail{}, failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return rulesDetail{}, failure
	}
	if code, ok := integerValue(root, "ec"); !ok || code != 0 {
		return rulesDetail{}, incompatible("RULES_LIST_SHAPE_INVALID")
	}
	rawEntries, ok := root["list"].([]any)
	if !ok {
		return rulesDetail{}, incompatible("RULES_LIST_SHAPE_INVALID")
	}
	detail := rulesDetail{
		entries:  make([]rulesEntry, 0, len(rawEntries)),
		selected: make(map[string]bool, len(rawEntries)),
	}
	for _, raw := range rawEntries {
		entry, ok := raw.(map[string]any)
		if !ok {
			return rulesDetail{}, incompatible("RULES_LIST_SHAPE_INVALID")
		}
		name, okName := stringValue(entry["name"])
		text, okData := stringValue(entry["data"])
		if !okName || !okData {
			return rulesDetail{}, incompatible("RULES_LIST_SHAPE_INVALID")
		}
		if _, duplicate := detail.selected[name]; duplicate {
			return rulesDetail{}, incompatible("RULES_LIST_SHAPE_INVALID")
		}
		isSelected := false
		if rawSelected, present := entry["selected"]; present {
			value, ok := rawSelected.(bool)
			if !ok {
				return rulesDetail{}, incompatible("RULES_LIST_SHAPE_INVALID")
			}
			isSelected = value
		}
		detail.entries = append(detail.entries, rulesEntry{name: name, data: text})
		detail.selected[name] = isSelected
	}
	// 三个 property 的判定方式不同，必须分别对齐 Whistle 自己的语义，见两个 helper 的说明。
	if detail.backRulesFirst, failure = enabledOnlyWhenTrue(root, "backRulesFirst"); failure != nil {
		return rulesDetail{}, failure
	}
	if detail.allowMultipleChoice, failure = truthyProperty(root, "allowMultipleChoice"); failure != nil {
		return rulesDetail{}, failure
	}
	if detail.defaultRulesDisabled, failure = truthyProperty(root, "defaultRulesIsDisabled"); failure != nil {
		return rulesDetail{}, failure
	}
	return detail, nil
}

// enabledOnlyWhenTrue 按 Whistle 的 `property === true` 判定读取一个“只看字面 true”的开关。
//
// 依据 lib/rules/util.js：`backRulesFirst = !config.disabledBackOption &&
// propertiesStorage.getProperty('backRulesFirst') === true`。因此字符串 "1" 或数字 1 在 Whistle 里
// **不会**反转优先级；把它们报成 true 会让 ADR 0017 R21 的顺序校验基于错误前提。object/array 不是
// 合法 property 值，仍显式拒绝。
func enabledOnlyWhenTrue(parent map[string]any, key string) (bool, *Failure) {
	raw, present := parent[key]
	if !present || raw == nil {
		return false, nil
	}
	switch typed := raw.(type) {
	case bool:
		return typed, nil
	case float64, string:
		return false, nil
	default:
		return false, incompatible("RULES_LIST_SHAPE_INVALID")
	}
}

// truthyProperty 按 JS Boolean(value) 读取一个真值判断的开关。
//
// 依据 lib/rules/util.js：`allowMultipleChoice` 用 `!!propertiesStorage.getProperty(...)`，
// `disabledDefalutRules` 直接参与 `||` 判断，两者都是 JS 真值语义（非空字符串、非零数字都算 true）。
// 未设置的 property 被 JSON.stringify 省略（或显式 null），按 false 处理；object/array 说明响应不是
// 预期的 rules/list，显式拒绝。
func truthyProperty(parent map[string]any, key string) (bool, *Failure) {
	raw, present := parent[key]
	if !present || raw == nil {
		return false, nil
	}
	value, ok := truthy(raw)
	if !ok {
		return false, incompatible("RULES_LIST_SHAPE_INVALID")
	}
	return value, nil
}

// postAck 发送一次只需要 ec:0 的 POST。
func (c *Client) postAck(ctx context.Context, path string, form url.Values) *Failure {
	data, failure := c.request(ctx, "POST", path, form)
	if failure != nil {
		return failure
	}
	root, failure := decodeObject(data)
	if failure != nil {
		return failure
	}
	if code, ok := integerValue(root, "ec"); !ok || code != 0 {
		return incompatible("MUTATION_ACK_INVALID")
	}
	return nil
}

// repairRequest 把 Repair 映射成固定 endpoint 与 form body。
func repairRequest(repair Repair) (string, url.Values, *Failure) {
	switch repair.Kind {
	case RepairHTTPSIntercept:
		return "/cgi-bin/intercept-https-connects", url.Values{"interceptHttpsConnects": []string{"1"}}, nil
	case RepairMultipleChoice:
		return "/cgi-bin/rules/allow-multiple-choice", url.Values{"allowMultipleChoice": []string{"1"}}, nil
	case RepairRules:
		return "/cgi-bin/rules/disable-all-rules", url.Values{"disabledAllRules": []string{"0"}}, nil
	case RepairGlobalPlugins:
		return "/cgi-bin/plugins/disable-all-plugins", url.Values{"disabledAllPlugins": []string{"0"}}, nil
	case RepairEnabledPlugin:
		if repair.Protocol == "" {
			return "", nil, incompatible("MUTATION_REQUEST_INVALID")
		}
		return "/cgi-bin/plugins/disable-plugin",
			url.Values{"name": []string{repair.Protocol}, "disabled": []string{"0"}}, nil
	default:
		return "", nil, incompatible("MUTATION_REQUEST_INVALID")
	}
}

// decodeObject 把响应解析成 JSON object；数组、标量和非法 JSON 都返回 incompatible。
func decodeObject(data []byte) (map[string]any, *Failure) {
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil || root == nil {
		return nil, incompatible("RESPONSE_JSON_INVALID")
	}
	return root, nil
}

// normalizeDisabledPlugins 校验 key 形状并把值折算成 bool。
//
// 2.10.9 的 disable-plugin.js 写入数字 1，因此不能只接受 JSON bool；object/array 不是合法
// disabled 标记，返回 false。
func normalizeDisabledPlugins(raw map[string]any) (map[string]bool, bool) {
	normalized := make(map[string]bool, len(raw))
	for key, value := range raw {
		if !pluginKeyPattern(key) {
			return nil, false
		}
		flag, ok := truthy(value)
		if !ok {
			return nil, false
		}
		normalized[key] = flag
	}
	return normalized, true
}

// normalizePluginRegistry 归一化 registry：只接受 `<protocol>:` key 且字段完整的条目。
//
// 形状不完整的条目跳过而不是制造半条 plugin 记录；additive 字段忽略。
func normalizePluginRegistry(raw map[string]any) []PluginEntry {
	entries := make([]PluginEntry, 0, len(raw))
	for key, value := range raw {
		if !strings.HasSuffix(key, ":") {
			continue
		}
		entry, ok := value.(map[string]any)
		if !ok {
			continue
		}
		protocol := strings.TrimSuffix(key, ":")
		if protocol == "" {
			continue
		}
		moduleName, okModule := nonEmptyString(entry["moduleName"])
		version, okVersion := nonEmptyString(entry["version"])
		path, okPath := nonEmptyString(entry["path"])
		if !okModule || !okVersion || !okPath {
			continue
		}
		entries = append(entries, PluginEntry{Protocol: protocol, ModuleName: moduleName, Version: version, Path: path})
	}
	sort.Slice(entries, func(left, right int) bool {
		return entries[left].Protocol < entries[right].Protocol
	})
	return entries
}

// pluginKeyPattern 是 disabledPlugins/registry protocol 的允许 key 形状。
func pluginKeyPattern(key string) bool {
	if key == "" || key[0] < 'a' || key[0] > 'z' {
		return false
	}
	for index := 1; index < len(key); index++ {
		value := key[index]
		if (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9') || value == '_' || value == '-' {
			continue
		}
		return false
	}
	return true
}

// truthy 复现 JS Boolean(value) 在本协议字段上的语义。
func truthy(value any) (bool, bool) {
	switch typed := value.(type) {
	case nil:
		return false, true
	case bool:
		return typed, true
	case float64:
		return typed != 0, true
	case string:
		return typed != "", true
	default:
		return false, false
	}
}

// objectValue 读取一个必须是 JSON object 的字段。
func objectValue(parent map[string]any, key string) (map[string]any, bool) {
	value, ok := parent[key].(map[string]any)
	return value, ok
}

// positiveInteger 接受 JSON number 表示的正整数；非整数、0、负数与字符串都不接受。
func positiveInteger(value any) (int, bool) {
	number, ok := value.(float64)
	if !ok || number < 1 || number > 1<<53 {
		return 0, false
	}
	converted := int(number)
	if float64(converted) != number {
		return 0, false
	}
	return converted, true
}

// integerValue 接受 JSON number 表示的整数（含 0）。
func integerValue(parent map[string]any, key string) (int, bool) {
	number, ok := parent[key].(float64)
	if !ok || number < -(1<<53) || number > 1<<53 {
		return 0, false
	}
	converted := int(number)
	if float64(converted) != number {
		return 0, false
	}
	return converted, true
}

// nonEmptyString 接受非空字符串。
func nonEmptyString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok && text != ""
}

// stringValue 接受任意字符串（含空串）。
func stringValue(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// boolValue 只接受 JSON bool。
func boolValue(value any) (bool, bool) {
	flag, ok := value.(bool)
	return flag, ok
}

// stringList 校验 array of strings。
func stringList(value any) ([]string, bool) {
	raw, ok := value.([]any)
	if !ok {
		return nil, false
	}
	list := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok {
			return nil, false
		}
		list = append(list, text)
	}
	return list, true
}

// contains 判断字符串列表是否包含目标。
func contains(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

// incompatible 构造协议不兼容失败。
func incompatible(reason string) *Failure {
	return &Failure{Kind: FailureIncompatible, Reason: reason}
}
