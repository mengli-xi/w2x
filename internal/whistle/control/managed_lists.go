package control

import (
	"context"
	"net/url"
)

// 本文件是 Whistle 2.10.9 managed Rules list 的读写适配器。
//
// 它只负责“把指定 named list 的完整正文/selected 位/顺序放到 Whistle 上，并把 Whistle 的当前事实读回”；
// 不解释 Rule DSL、不合成正文、不判断 drift、不决定何时物化。所有写入都只返回 Whistle 的
// acknowledgement 和一次 read-back 快照，效果是否满足调用方的期望必须由调用方自己比对（body、
// selected、order 三项都要比对，Whistle 的 ack 不能替代其中任何一项）。

const (
	// ManagedRecordActiveListName 是 active Round 物化 Record Rules 的固定规则名。
	//
	// ADR 0017 R21 要求它始终排在 ManagedSessionListName 之前，因此读回顺序必须能区分两者。
	ManagedRecordActiveListName = "w2x-record-active-managed"

	// DefaultListName 是 Whistle 固定 Default list 的名字。
	//
	// 它不在 rules storage 的 filesOrder 里（是独立 property），本适配器只读不写：写入它等同于改写
	// Whistle 全局默认规则，属于非目标。
	DefaultListName = "Default"

	// MaxManagedListFormBytes 是 Whistle 2.10.9 cgi 请求体的解析上限。
	//
	// 依据 biz/webui/lib/index.js：`PARSE_CONF = { extended: true, limit: '3mb' }`，body-parser 的
	// '3mb' 是 3 * 1024 * 1024 字节，且按请求体原始字节（即 urlencoded 之后的 form 字符串）计。超过时
	// body-parser 在进入 handler 之前就返回 413，所以本地预检必须在发请求之前完成，否则调用方会拿到
	// 一个“既没生效也不知道为什么”的结果。
	MaxManagedListFormBytes = 3 * 1024 * 1024

	// MaxListResponseBytes 是 managed list 读回的响应上限。
	//
	// 普通 control 请求仍用 MaxResponseBytes（1 MiB）。list 读回不能用它：写入侧上限是按 *编码后* form
	// 计 3 MiB，单份正文原始字节不超过 3 MiB，JSON 序列化还要给换行/引号加转义（最坏 2 倍），两份
	// managed list 合计可达约 6 MiB，再加上 JSON 转义余量。这里取 16 MiB，超限仍是显式
	// RESPONSE_TOO_LARGE，不做截断。
	MaxListResponseBytes = 16 * 1024 * 1024
)

// ReasonManagedListFormTooLarge 是 managed list form 超过 3 MiB 上限的稳定原因码。
const ReasonManagedListFormTooLarge = "MANAGED_LIST_FORM_TOO_LARGE"

// list2Snapshot 是 /cgi-bin/rules/list2 的正文与顺序。
//
// 顺序来自 2.10.9 list2.js 写入的 "" key：它是 `['Default', ...filesOrder]`，Default 恒在首位（除非
// Default 正文缺失，见下）。正文 map 里的 Default 可能缺席，因为 fresh storage 的 defaultRules 是
// undefined，JSON.stringify 会省略该 key。
type list2Snapshot struct {
	order  []string
	bodies map[string]string
}

// rulesEntry 是 /cgi-bin/rules/list 中的一个 named list。
type rulesEntry struct {
	name string
	data string
}

// rulesDetail 是 /cgi-bin/rules/list 中影响 managed list 判读的字段。
//
// 它同时提供正文（用于与 list2 交叉校验）、selected 位以及两个影响优先级的 Whistle 设置：
// backRulesFirst 反转 list 优先级，allowMultipleChoice 决定 select 是追加还是替换整个 selectedList。
type rulesDetail struct {
	entries              []rulesEntry
	selected             map[string]bool
	backRulesFirst       bool
	allowMultipleChoice  bool
	defaultRulesDisabled bool
}

// ManagedListState 是单个 named list 的正文与 selected 位。
type ManagedListState struct {
	// Value 是 list2 读到的完整正文；Present 为 false 时无意义。
	Value string
	// Present 表示该 named list 在 Whistle storage 中存在（Default 由 Whistle 自己保证）。
	Present bool
	// Selected 表示该 list 当前参与规则解析。
	Selected bool
}

// ManagedLists 是一次读回的完整 managed list 事实。
//
// 它是“Whistle 此刻的样子”，不是期望状态：调用方必须把它与 desired 渲染结果逐项比对后才能宣称生效。
// Order、Bodies、Selected 三份视图来自两次 GET，读回时已交叉校验一致；不一致会返回
// MANAGED_LISTS_INCONSISTENT，而不是把撕裂的视图当成事实。
type ManagedLists struct {
	// Order 是 list2 的 "" 顺序（含 Default），即 Whistle 解析规则的 list 顺序。
	Order []string
	// Bodies 是 name -> 正文；Default 可能缺席。
	Bodies map[string]string
	// Selected 是 name -> selected；Default 的值由 DefaultRulesDisabled 反推。
	Selected map[string]bool
	// DefaultRulesDisabled 是 Whistle 的 `disabledDefalutRules` property（拼写沿用 Whistle）。
	DefaultRulesDisabled bool
	// BackRulesFirst 表示 Whistle 是否反转 list 优先级（打开时前一条规则反而优先）。
	BackRulesFirst bool
	// AllowMultipleChoice 表示 select 是否追加而不是替换 selectedList。
	//
	// 为 false 时 select 一个 list 会清空其他 list 的 selected 位（见 2.10.9 util.selectRulesFile），
	// w2x 的“两份列表同时 selected”前提就失效了；握手已经把它修正为 true 并读回验证。
	AllowMultipleChoice bool
}

// List 返回指定 named list 的正文与 selected 位。
func (m ManagedLists) List(name string) ManagedListState {
	value, present := m.Bodies[name]
	return ManagedListState{Value: value, Present: present, Selected: m.Selected[name]}
}

// Index 返回 name 在 Order 中的下标；不存在返回 -1。
//
// ADR 0017 R21 的局部优先要求 Record list 排在 Session list 之前，调用方用
// `Index(record) < Index(session)` 校验，两个下标都必须非负。
func (m ManagedLists) Index(name string) int {
	for index, item := range m.Order {
		if item == name {
			return index
		}
	}
	return -1
}

// CheckManagedListForm 在发请求前按实际编码后的 form 字节检查 Whistle 的 3 MiB 上限。
//
// 必须在任何 Whistle effect 之前调用：超限时 Whistle 会在 handler 前返回 413，本地预检把它变成
// 稳定的、可诊断的 typed failure，避免把“没生效”和“不确定是否生效”混在一起。返回的 Failure 带
// Limit/Maximum/Actual，便于上层映射成公开错误 details。
func CheckManagedListForm(name, value string) *Failure {
	encoded := managedListForm(name, value).Encode()
	if len(encoded) <= MaxManagedListFormBytes {
		return nil
	}
	return &Failure{
		Kind:    FailureLimit,
		Reason:  ReasonManagedListFormTooLarge,
		Limit:   "managedListEncodedRequestBytes",
		Maximum: MaxManagedListFormBytes,
		Actual:  len(encoded),
	}
}

// ReadManagedLists 读取全部 named list 的正文、selected 位、顺序与优先级设置。
//
// 它固定发两次 GET（list2 拿正文与顺序，list 拿 selected 与 backRulesFirst/allowMultipleChoice），
// 并在返回前交叉校验两者：两次读之间 Whistle 可能被别的客户端改动，撕裂的结果不能当事实。响应上限
// 用 MaxListResponseBytes，其它端点仍是 1 MiB。
func (c *Client) ReadManagedLists(ctx context.Context) (ManagedLists, *Failure) {
	snapshot, failure := c.readList2(ctx)
	if failure != nil {
		return ManagedLists{}, failure
	}
	detail, failure := c.readRulesDetail(ctx)
	if failure != nil {
		return ManagedLists{}, failure
	}
	if failure := crossCheckManagedLists(snapshot, detail); failure != nil {
		return ManagedLists{}, failure
	}
	selected := make(map[string]bool, len(detail.selected)+1)
	for name, isSelected := range detail.selected {
		selected[name] = isSelected
	}
	// Default 不出现在 rules/list 的 list 数组里，它的“selected”就是 default rules 未禁用。
	selected[DefaultListName] = !detail.defaultRulesDisabled
	return ManagedLists{
		Order:                snapshot.order,
		Bodies:               snapshot.bodies,
		Selected:             selected,
		DefaultRulesDisabled: detail.defaultRulesDisabled,
		BackRulesFirst:       detail.backRulesFirst,
		AllowMultipleChoice:  detail.allowMultipleChoice,
	}, nil
}

// WriteManagedList 写入 named list 的完整正文并设置 selected 位。
//
// 顺序固定为 add → select/unselect → read-back：2.10.9 的 add 只保证正文，select 才让它参与解析；
// 两者都只返回 ack。返回值是写后的 read-back 快照，可能仍不满足调用方期望（例如并发改动），因此调用方
// 必须自己比对 body、selected 和 order。name 为 Default、空串或含控制字符时直接失败，不发请求。
//
// 即使 list 已经是目标 selected 状态也照常发一次 select：2.10.9 的 select handler 总会调用
// parseRules()，是“正文已落地”变成“规则已生效”的同步点；省掉它就只能等 rules 目录的文件监听，
// 会把一次成功写入变成“稍后才生效”的不确定行为。
func (c *Client) WriteManagedList(ctx context.Context, name, value string, selected bool) (ManagedLists, *Failure) {
	if failure := validateManagedListName(name); failure != nil {
		return ManagedLists{}, failure
	}
	if failure := CheckManagedListForm(name, value); failure != nil {
		return ManagedLists{}, failure
	}
	form := managedListForm(name, value)
	if failure := c.postAck(ctx, "/cgi-bin/rules/add", form); failure != nil {
		return ManagedLists{}, failure
	}
	if failure := c.applyManagedListSelection(ctx, name, form, selected); failure != nil {
		return ManagedLists{}, failure
	}
	return c.ReadManagedLists(ctx)
}

// SelectManagedList 让 named list 参与规则解析。
//
// value 必须是被选 list 的完整正文：2.10.9 的 select handler 先 `rules.add(name, value)` 再 select，
// 不传 value 会把正文覆盖成空串。本方法不替调用方读旧正文，因为那会掩盖调用方尚未决定正文的事实。
func (c *Client) SelectManagedList(ctx context.Context, name, value string) (ManagedLists, *Failure) {
	return c.changeManagedListSelection(ctx, name, value, true)
}

// UnselectManagedList 让 named list 停止参与规则解析，语义与 SelectManagedList 对称。
//
// 同样必须携带完整正文：2.10.9 的 unselect handler 也会先 `rules.add(name, value)`。
func (c *Client) UnselectManagedList(ctx context.Context, name, value string) (ManagedLists, *Failure) {
	return c.changeManagedListSelection(ctx, name, value, false)
}

// MoveManagedListToTop 把 named list 放到所有 named list 之前（Default 仍固定在最前）。
//
// 已经处于最前时不发写请求。移动后返回 read-back 快照；调用方必须自己确认顺序，ack 不证明顺序。
func (c *Client) MoveManagedListToTop(ctx context.Context, name string) (ManagedLists, *Failure) {
	if failure := validateManagedListName(name); failure != nil {
		return ManagedLists{}, failure
	}
	current, failure := c.ReadManagedLists(ctx)
	if failure != nil {
		return ManagedLists{}, failure
	}
	position := current.Index(name)
	if position < 0 {
		return ManagedLists{}, missingManagedList(name)
	}
	if position == current.firstManagedListIndex() {
		return current, nil
	}
	if failure := c.postMoveAck(ctx, "/cgi-bin/rules/move-top", url.Values{"name": []string{name}}); failure != nil {
		return ManagedLists{}, failure
	}
	return c.ReadManagedLists(ctx)
}

// MoveManagedListBefore 保证 name 排在 target 之前（不保证紧邻，中间可以有别的 list）。
//
// 已经满足时不发写请求。两个 list 任一不存在都直接失败，不发请求。需要避开 2.10.9 的一个行为：
// `/cgi-bin/rules/move-to` 的 toTop 在“向下移动”（from 在 to 之前）时会插到目标之后，而不是之前；
// 因此这里只在 name 当前位于 target 之后时才用它，此时插入点正好落在 target 之前。
func (c *Client) MoveManagedListBefore(ctx context.Context, name, target string) (ManagedLists, *Failure) {
	if failure := validateManagedListName(name); failure != nil {
		return ManagedLists{}, failure
	}
	if failure := validateManagedListName(target); failure != nil {
		return ManagedLists{}, failure
	}
	if name == target {
		return ManagedLists{}, invalidManagedListRequest("MANAGED_LIST_MOVE_SAME_NAME")
	}
	current, failure := c.ReadManagedLists(ctx)
	if failure != nil {
		return ManagedLists{}, failure
	}
	from := current.Index(name)
	if from < 0 {
		return ManagedLists{}, missingManagedList(name)
	}
	to := current.Index(target)
	if to < 0 {
		return ManagedLists{}, invalidManagedListRequest("MANAGED_LIST_TARGET_MISSING")
	}
	if from < to {
		return current, nil
	}
	form := url.Values{
		"from":  []string{name},
		"to":    []string{target},
		"toTop": []string{"true"},
	}
	if failure := c.postMoveAck(ctx, "/cgi-bin/rules/move-to", form); failure != nil {
		return ManagedLists{}, failure
	}
	return c.ReadManagedLists(ctx)
}

// changeManagedListSelection 是 select/unselect 的公共实现。
func (c *Client) changeManagedListSelection(ctx context.Context, name, value string, selected bool) (ManagedLists, *Failure) {
	if failure := validateManagedListName(name); failure != nil {
		return ManagedLists{}, failure
	}
	if failure := CheckManagedListForm(name, value); failure != nil {
		return ManagedLists{}, failure
	}
	if failure := c.applyManagedListSelection(ctx, name, managedListForm(name, value), selected); failure != nil {
		return ManagedLists{}, failure
	}
	return c.ReadManagedLists(ctx)
}

// applyManagedListSelection 发送 select 或 unselect 并校验 ack 里的 selected 列表。
//
// ack 的 list 是 Whistle 返回的 getSelectedList()，用它只能证明“Whistle 自认为改了 selected 位”；
// 真实效果仍要 read-back。ack 里 name 的成员关系与请求意图不符直接判为 malformed ack，避免把
// 被 allowMultipleChoice=false 悄悄替换掉的选中列表当成成功。
func (c *Client) applyManagedListSelection(ctx context.Context, name string, form url.Values, selected bool) *Failure {
	path := "/cgi-bin/rules/unselect"
	if selected {
		path = "/cgi-bin/rules/select"
	}
	data, failure := c.request(ctx, "POST", path, form)
	if failure != nil {
		return failure
	}
	ack, failure := decodeObject(data)
	if failure != nil {
		return failure
	}
	if code, ok := integerValue(ack, "ec"); !ok || code != 0 {
		return incompatible("MUTATION_ACK_INVALID")
	}
	selectedNames, ok := stringList(ack["list"])
	if !ok || contains(selectedNames, name) != selected {
		return incompatible("MUTATION_ACK_INVALID")
	}
	return nil
}

// postMoveAck 发送一次 order mutation 并校验 ec。
//
// 2.10.9 的 move-top/move-to 用 ec:2 表示“目标 list 不存在/不可移动”（move-top.js 对 Default 和不存在的
// 名字都返回 2）。这属于状态漂移而不是协议不兼容，但同样不能算成功。
func (c *Client) postMoveAck(ctx context.Context, path string, form url.Values) *Failure {
	data, failure := c.request(ctx, "POST", path, form)
	if failure != nil {
		return failure
	}
	ack, failure := decodeObject(data)
	if failure != nil {
		return failure
	}
	code, ok := integerValue(ack, "ec")
	if !ok {
		return incompatible("MUTATION_ACK_INVALID")
	}
	if code != 0 {
		return incompatible("MANAGED_LIST_MOVE_REJECTED")
	}
	return nil
}

// firstManagedListIndex 返回 Order 中第一个真正的 named list 下标（跳过 Default）。
func (m ManagedLists) firstManagedListIndex() int {
	for index, name := range m.Order {
		if name != DefaultListName {
			return index
		}
	}
	return -1
}

// managedListForm 是 add/select/unselect 三个 endpoint 共用的 form body。
//
// 三者都必须带 name 和完整 value：add 只写正文，select/unselect 会先 add 再改 selected 位，缺 value
// 就等于把正文清空。
func managedListForm(name, value string) url.Values {
	return url.Values{"name": []string{name}, "value": []string{value}}
}

// validateManagedListName 拒绝不能由 w2x 管理的 list 名。
//
// Default 属于 Whistle 全局默认规则，写它会跨 Session 影响所有实例；含控制字符（尤其 `\r`，它是
// Whistle 的 group 前缀）或恰好为空的 name 会让 add/select 落到不可预测的 storage 结构上。
func validateManagedListName(name string) *Failure {
	if name == "" || name == DefaultListName {
		return invalidManagedListRequest("MANAGED_LIST_NAME_INVALID")
	}
	for index := 0; index < len(name); index++ {
		if value := name[index]; value < 0x20 || value == 0x7f {
			return invalidManagedListRequest("MANAGED_LIST_NAME_INVALID")
		}
	}
	return nil
}

// crossCheckManagedLists 校验 list2 与 list 两次读回是否描述同一份状态。
//
// 两次 GET 不是事务，中间的并发改动会读出一个“正文来自旧状态、selected 来自新状态”的撕裂视图；
// 一旦把它当成事实写进 HEAD，后续的 drift 判定就全错了。因此这里要求：文件顺序一致、每个文件的正文
// 一致，任一不一致都返回 MANAGED_LISTS_INCONSISTENT，让调用方重新读。
func crossCheckManagedLists(snapshot list2Snapshot, detail rulesDetail) *Failure {
	files := make([]string, 0, len(snapshot.order))
	for _, name := range snapshot.order {
		if name == DefaultListName {
			continue
		}
		files = append(files, name)
	}
	if len(files) != len(detail.entries) {
		return incompatible("MANAGED_LISTS_INCONSISTENT")
	}
	for index, entry := range detail.entries {
		if entry.name != files[index] {
			return incompatible("MANAGED_LISTS_INCONSISTENT")
		}
		if snapshot.bodies[entry.name] != entry.data {
			return incompatible("MANAGED_LISTS_INCONSISTENT")
		}
	}
	return nil
}

// missingManagedList 描述“要操作的 list 不在 Whistle 上”。
func missingManagedList(name string) *Failure {
	return invalidManagedListRequest("MANAGED_LIST_MISSING")
}

// invalidManagedListRequest 构造调用前提不满足的 failure；它一定发生在任何 Whistle effect 之前。
func invalidManagedListRequest(reason string) *Failure {
	return &Failure{Kind: FailureInvalid, Reason: reason}
}
