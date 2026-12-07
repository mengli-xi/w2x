package control

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// fakeRules 是一个最小的 Whistle rules storage 模拟。
//
// 它按 2.10.9 的真实行为建模，而不是复刻适配器的实现：
//   - list2 的 "" 顺序恒为 ["Default", ...filesOrder]，Default 正文为空时省略 key；
//   - 未显式设置的 property 不出现在 rules/list 里（JSON.stringify 丢掉 undefined）；
//   - add 只改正文，select/unselect 先 add 再改 selected 位（因此必须携带完整 value）；
//   - move-to 的 toTop 在“向下移动”时插到目标之后，与 storage.moveTo 的 splice 顺序一致。
//
// 这样适配器一旦用错 endpoint 或漏传 value，测试就会在真实语义上失败，而不是跟着实现一起错。
type fakeRules struct {
	order               []string
	bodies              map[string]string
	selected            []string
	defaultRules        string
	defaultRulesPresent bool
	backRulesFirst      bool
	backRulesFirstSet   bool
	multiChoice         bool
	multiChoiceSet      bool
	omitFlags           bool
	// requests 记录收到的请求，用于断言某些分支“不发请求”。
	requests []string
}

// newFakeRules 建立与 fresh Whistle storage 等价的空状态。
func newFakeRules() *fakeRules {
	return &fakeRules{bodies: map[string]string{}}
}

// handler 返回带测试断言的 HTTP handler。
func (f *fakeRules) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(response http.ResponseWriter, request *http.Request) {
		f.handle(t, response, request)
	}
}

func (f *fakeRules) handle(t *testing.T, response http.ResponseWriter, request *http.Request) {
	t.Helper()
	f.requests = append(f.requests, request.Method+" "+request.URL.Path)
	switch request.URL.Path {
	case "/cgi-bin/rules/list2":
		names := append([]string{DefaultListName}, f.order...)
		payload := map[string]any{"": names}
		if f.defaultRulesPresent {
			payload[DefaultListName] = f.defaultRules
		}
		for _, name := range f.order {
			payload[name] = f.bodies[name]
		}
		writeTestJSON(t, response, payload)
	case "/cgi-bin/rules/list":
		entries := make([]any, 0, len(f.order))
		for index, name := range f.order {
			entries = append(entries, map[string]any{
				"index":    index,
				"name":     name,
				"data":     f.bodies[name],
				"selected": f.isSelected(name),
			})
		}
		payload := map[string]any{"ec": 0, "enabledCount": len(f.selected), "list": entries}
		if f.defaultRulesPresent {
			payload["defaultRules"] = f.defaultRules
		}
		if !f.omitFlags {
			if f.multiChoiceSet {
				payload["allowMultipleChoice"] = f.multiChoice
			}
			if f.backRulesFirstSet {
				payload["backRulesFirst"] = f.backRulesFirst
			}
		}
		writeTestJSON(t, response, payload)
	case "/cgi-bin/rules/add":
		form := parseForm(t, request)
		f.writeBody(form.Get("name"), form.Get("value"))
		writeJSON(t, response, `{"ec":0}`)
	case "/cgi-bin/rules/select":
		form := parseForm(t, request)
		// 2.10.9 select.js 先 rules.add(name, value) 再 select：漏传 value 就等于清空正文。
		f.writeBody(form.Get("name"), form.Get("value"))
		name := form.Get("name")
		if name == DefaultListName || !f.exists(name) {
			// selectRulesFile 对不存在的文件直接返回，但 handler 仍然回 ec:0 和当前选中列表。
			writeTestJSON(t, response, map[string]any{"ec": 0, "list": f.selected})
			return
		}
		if !f.multiChoice {
			// allowMultipleChoice=false 时 select 会替换整个 selectedList。
			f.selected = nil
		}
		if !f.isSelected(name) {
			f.selected = append(f.selected, name)
		}
		writeTestJSON(t, response, map[string]any{"ec": 0, "list": f.selected})
	case "/cgi-bin/rules/unselect":
		form := parseForm(t, request)
		f.writeBody(form.Get("name"), form.Get("value"))
		name := form.Get("name")
		kept := f.selected[:0]
		for _, item := range f.selected {
			if item != name {
				kept = append(kept, item)
			}
		}
		f.selected = kept
		writeTestJSON(t, response, map[string]any{"ec": 0, "list": f.selected})
	case "/cgi-bin/rules/move-top":
		form := parseForm(t, request)
		name := form.Get("name")
		if name == DefaultListName || !f.exists(name) {
			writeJSON(t, response, `{"ec":2}`)
			return
		}
		f.order = append([]string{name}, removeName(f.order, name)...)
		writeJSON(t, response, `{"ec":0}`)
	case "/cgi-bin/rules/move-to":
		form := parseForm(t, request)
		from, to := form.Get("from"), form.Get("to")
		fromIndex, toIndex := indexOf(f.order, from), indexOf(f.order, to)
		if fromIndex < 0 || toIndex < 0 || fromIndex == toIndex {
			writeJSON(t, response, `{"ec":2}`)
			return
		}
		// 复刻 storage.moveTo 的 splice 顺序：先按移动前的下标删除，再按同一个下标插入。
		order := removeAt(f.order, fromIndex)
		f.order = insertAt(order, toIndex, from)
		writeJSON(t, response, `{"ec":0}`)
	default:
		response.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeRules) exists(name string) bool {
	_, ok := f.bodies[name]
	return ok
}

func (f *fakeRules) isSelected(name string) bool {
	return indexOf(f.selected, name) >= 0
}

func (f *fakeRules) writeBody(name, value string) {
	if name == DefaultListName {
		f.defaultRules = value
		f.defaultRulesPresent = value != ""
		return
	}
	if name == "" {
		return
	}
	if _, ok := f.bodies[name]; !ok {
		f.order = append(f.order, name)
	}
	f.bodies[name] = value
}

// parseForm 解析 urlencoded 请求体。
func parseForm(t *testing.T, request *http.Request) url.Values {
	t.Helper()
	if err := request.ParseForm(); err != nil {
		t.Fatalf("ParseForm: %v", err)
	}
	return request.PostForm
}

// indexOf 返回 name 的下标，不存在返回 -1。
func indexOf(list []string, name string) int {
	for index, item := range list {
		if item == name {
			return index
		}
	}
	return -1
}

// removeName 删除 name 并返回新切片。
func removeName(list []string, name string) []string {
	return removeAt(list, indexOf(list, name))
}

// removeAt 删除指定下标；下标越界时原样返回。
func removeAt(list []string, index int) []string {
	if index < 0 || index >= len(list) {
		return append([]string{}, list...)
	}
	copied := append([]string{}, list[:index]...)
	return append(copied, list[index+1:]...)
}

// insertAt 在下标处插入；下标越界时追加到末尾。
func insertAt(list []string, index int, name string) []string {
	if index < 0 || index > len(list) {
		return append(append([]string{}, list...), name)
	}
	copied := append([]string{}, list[:index]...)
	copied = append(copied, name)
	return append(copied, list[index:]...)
}

func TestReadManagedListsReadsOrderSelectionAndFlags(t *testing.T) {
	fake := newFakeRules()
	fake.writeBody(ManagedRecordActiveListName, "a.test statusCode://418\n")
	fake.writeBody(ManagedSessionListName, "* enable://intercept\n")
	fake.writeBody("user-owned", "keep.me\n")
	fake.selected = []string{ManagedSessionListName, ManagedRecordActiveListName}
	fake.defaultRules = "default.test statusCode://500\n"
	fake.defaultRulesPresent = true
	fake.backRulesFirst = true
	fake.backRulesFirstSet = true
	fake.multiChoice = true
	fake.multiChoiceSet = true

	client := newTestClient(t, fake.handler(t))
	lists, failure := client.ReadManagedLists(context.Background())
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	expectedOrder := []string{DefaultListName, ManagedRecordActiveListName, ManagedSessionListName, "user-owned"}
	if strings.Join(lists.Order, ",") != strings.Join(expectedOrder, ",") {
		t.Fatalf("order = %v", lists.Order)
	}
	if lists.Index(ManagedRecordActiveListName) >= lists.Index(ManagedSessionListName) {
		t.Fatalf("record list must be verifiably before session list: %v", lists.Order)
	}
	if lists.Index("missing") != -1 {
		t.Fatalf("missing list index = %d", lists.Index("missing"))
	}
	session := lists.List(ManagedSessionListName)
	if !session.Present || session.Value != "* enable://intercept\n" || !session.Selected {
		t.Fatalf("session = %+v", session)
	}
	record := lists.List(ManagedRecordActiveListName)
	if !record.Present || record.Value != "a.test statusCode://418\n" || !record.Selected {
		t.Fatalf("record = %+v", record)
	}
	userOwned := lists.List("user-owned")
	if !userOwned.Present || userOwned.Selected {
		t.Fatalf("user-owned = %+v", userOwned)
	}
	if absent := lists.List("w2x-never-written"); absent.Present || absent.Selected {
		t.Fatalf("absent list = %+v", absent)
	}
	def := lists.List(DefaultListName)
	if !def.Present || def.Value != "default.test statusCode://500\n" || !def.Selected || lists.DefaultRulesDisabled {
		t.Fatalf("default = %+v disabled=%t", def, lists.DefaultRulesDisabled)
	}
	if !lists.BackRulesFirst || !lists.AllowMultipleChoice {
		t.Fatalf("flags = back=%t multi=%t", lists.BackRulesFirst, lists.AllowMultipleChoice)
	}
}

func TestReadManagedListsTreatsMissingFlagsAsFalse(t *testing.T) {
	// fresh storage 的 rules/list 只有 {ec,enabledCount,list}，Default 正文也缺席。
	fake := newFakeRules()
	client := newTestClient(t, fake.handler(t))
	lists, failure := client.ReadManagedLists(context.Background())
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	if lists.BackRulesFirst || lists.AllowMultipleChoice || lists.DefaultRulesDisabled {
		t.Fatalf("flags = %+v", lists)
	}
	if def := lists.List(DefaultListName); def.Present {
		t.Fatalf("fresh storage must report Default body absent: %+v", def)
	}
	if def := lists.List(DefaultListName); !def.Selected {
		t.Fatalf("default rules are enabled on fresh storage: %+v", def)
	}
}

func TestReadManagedListsFlagSemanticsMatchWhistle(t *testing.T) {
	// backRulesFirst 用 `=== true` 判定，字符串/数字不算打开；另外两个 property 走 JS 真值判定。
	client := newTestClient(t, func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/cgi-bin/rules/list2" {
			writeJSON(t, response, `{"":["Default"]}`)
			return
		}
		writeJSON(t, response, `{"ec":0,"backRulesFirst":"1","allowMultipleChoice":1,"defaultRulesIsDisabled":"yes","list":[]}`)
	})
	lists, failure := client.ReadManagedLists(context.Background())
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	if lists.BackRulesFirst {
		t.Fatalf(`Whistle treats backRulesFirst !== true as disabled: %+v`, lists)
	}
	if !lists.AllowMultipleChoice || !lists.DefaultRulesDisabled {
		t.Fatalf("JS truthiness must be applied to the other properties: %+v", lists)
	}
	if got := lists.List(DefaultListName); got.Selected {
		t.Fatalf("default selected must follow defaultRulesIsDisabled: %+v", got)
	}
}

func TestReadManagedListsRejectsTornViews(t *testing.T) {
	// list2 与 list 的正文/顺序不一致时不能把两次 GET 拼成“事实”。
	cases := map[string]http.HandlerFunc{
		"order": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default","b"],"Default":"","b":"x"}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"list":[{"name":"a","data":"x","selected":false}]}`)
		},
		"body": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default","a"],"Default":"","a":"old"}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"list":[{"name":"a","data":"new","selected":false}]}`)
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, handler)
			if _, failure := client.ReadManagedLists(context.Background()); failure == nil ||
				failure.Reason != "MANAGED_LISTS_INCONSISTENT" {
				t.Fatalf("failure = %+v", failure)
			}
		})
	}
}

func TestReadManagedListsRejectsInvalidShapes(t *testing.T) {
	list2 := func(body string) http.HandlerFunc {
		return func(response http.ResponseWriter, _ *http.Request) {
			writeJSON(t, response, body)
		}
	}
	cases := map[string]http.HandlerFunc{
		"list2 missing order": list2(`{"Default":""}`),
		"list2 non-string":    list2(`{"":["Default","a"],"Default":"","a":1}`),
		"list2 duplicate":     list2(`{"":["Default","a","a"],"Default":"","a":""}`),
		"list2 missing body":  list2(`{"":["Default","a"],"Default":""}`),
		"list ec": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default"]}`)
				return
			}
			writeJSON(t, response, `{"ec":1,"list":[]}`)
		},
		"list entry without data": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default","a"],"Default":"","a":""}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"list":[{"name":"a","selected":false}]}`)
		},
		"list selected not bool": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default","a"],"Default":"","a":""}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"list":[{"name":"a","data":"","selected":"yes"}]}`)
		},
		"backRulesFirst object": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default"]}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"backRulesFirst":{},"list":[]}`)
		},
		"allowMultipleChoice object": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default"]}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"allowMultipleChoice":[],"list":[]}`)
		},
		"defaultRulesIsDisabled object": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default"]}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"defaultRulesIsDisabled":{},"list":[]}`)
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, handler)
			if _, failure := client.ReadManagedLists(context.Background()); failure == nil ||
				failure.Kind != FailureIncompatible {
				t.Fatalf("failure = %+v", failure)
			}
		})
	}
}

func TestManagedListReadAcceptsResponseOverGenericLimit(t *testing.T) {
	// 两份 managed list 合计可达约 6 MiB，通用 1 MiB 上限会让正常读回失败。
	body := strings.Repeat("a", 2*1024*1024)
	fake := newFakeRules()
	fake.writeBody(ManagedSessionListName, body)
	client := newTestClient(t, fake.handler(t))
	lists, failure := client.ReadManagedLists(context.Background())
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	if got := lists.List(ManagedSessionListName); got.Value != body {
		t.Fatalf("body length = %d", len(got.Value))
	}

	// 其它端点仍然使用 1 MiB 上限：同样的 2 MiB 正文对 server-info 必须显式失败。
	oversize := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte(body))
	})
	if _, failure := oversize.ServerInfo(context.Background()); failure == nil || failure.Reason != "RESPONSE_TOO_LARGE" {
		t.Fatalf("server-info failure = %+v", failure)
	}
}

func TestRequestWithLimitRejectsOversizeResponse(t *testing.T) {
	client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte(strings.Repeat("a", 2048)))
	})
	if _, failure := client.requestWithLimit(context.Background(), "GET", "/cgi-bin/rules/list2", nil, 1024); failure == nil ||
		failure.Reason != "RESPONSE_TOO_LARGE" {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestWriteManagedListWritesBodyAndSelection(t *testing.T) {
	fake := newFakeRules()
	client := newTestClient(t, fake.handler(t))

	lists, failure := client.WriteManagedList(context.Background(), ManagedSessionListName, "* enable://intercept\n", true)
	if failure != nil {
		t.Fatalf("WriteManagedList: %v", failure)
	}
	if got := lists.List(ManagedSessionListName); !got.Present || got.Value != "* enable://intercept\n" || !got.Selected {
		t.Fatalf("snapshot = %+v", got)
	}
	if len(fake.order) != 1 || fake.order[0] != ManagedSessionListName {
		t.Fatalf("order = %v", fake.order)
	}

	// 未选中写入：必须走 unselect，正文照样落地。
	lists, failure = client.WriteManagedList(context.Background(), ManagedRecordActiveListName, "a.test statusCode://500\n", false)
	if failure != nil {
		t.Fatalf("WriteManagedList unselected: %v", failure)
	}
	if got := lists.List(ManagedRecordActiveListName); !got.Present || got.Selected {
		t.Fatalf("record snapshot = %+v", got)
	}
	if !contains(fake.requests, "POST /cgi-bin/rules/unselect") {
		t.Fatalf("requests = %v", fake.requests)
	}
}

func TestSelectAndUnselectManageListCarryFullValue(t *testing.T) {
	fake := newFakeRules()
	fake.writeBody(ManagedSessionListName, "old\n")
	client := newTestClient(t, fake.handler(t))

	lists, failure := client.SelectManagedList(context.Background(), ManagedSessionListName, "new\n")
	if failure != nil {
		t.Fatalf("SelectManagedList: %v", failure)
	}
	if got := lists.List(ManagedSessionListName); got.Value != "new\n" || !got.Selected {
		t.Fatalf("after select = %+v", got)
	}

	lists, failure = client.UnselectManagedList(context.Background(), ManagedSessionListName, "newer\n")
	if failure != nil {
		t.Fatalf("UnselectManagedList: %v", failure)
	}
	if got := lists.List(ManagedSessionListName); got.Value != "newer\n" || got.Selected {
		t.Fatalf("after unselect = %+v", got)
	}
}

func TestManagedListSelectionAckMismatch(t *testing.T) {
	// ack 里的 selected 列表与请求意图不符时不能当成功：例如 allowMultipleChoice=false 把
	// 其它 list 的 selected 位冲掉，ack 就会少掉本次没有请求的项。
	fake := newFakeRules()
	fake.writeBody(ManagedSessionListName, "x\n")
	client := newTestClient(t, func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/cgi-bin/rules/select" {
			writeJSON(t, response, `{"ec":0,"list":[]}`)
			return
		}
		fake.handle(t, response, request)
	})
	if _, failure := client.SelectManagedList(context.Background(), ManagedSessionListName, "x\n"); failure == nil ||
		failure.Reason != "MUTATION_ACK_INVALID" {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestManagedListFormLimitRejectsBeforeRequest(t *testing.T) {
	const name = "w2x-session-managed"
	prefix := len("name=") + len(name) + len("&value=")
	if failure := CheckManagedListForm(name, strings.Repeat("a", MaxManagedListFormBytes-prefix)); failure != nil {
		t.Fatalf("exactly at limit must pass: %+v", failure)
	}
	failure := CheckManagedListForm(name, strings.Repeat("a", MaxManagedListFormBytes-prefix+1))
	if failure == nil || failure.Kind != FailureLimit || failure.Reason != ReasonManagedListFormTooLarge {
		t.Fatalf("over limit = %+v", failure)
	}
	if failure.Maximum != MaxManagedListFormBytes || failure.Actual != MaxManagedListFormBytes+1 ||
		failure.Limit != "managedListEncodedRequestBytes" {
		t.Fatalf("limit details = %+v", failure)
	}
	if !strings.Contains(failure.Error(), ReasonManagedListFormTooLarge) {
		t.Fatalf("Error() = %q", failure.Error())
	}

	// 超限时三个写入口都必须在发请求之前失败。
	fake := newFakeRules()
	client := newTestClient(t, fake.handler(t))
	oversize := strings.Repeat("a", MaxManagedListFormBytes)
	for label, call := range map[string]func() *Failure{
		"write": func() *Failure {
			_, failure := client.WriteManagedList(context.Background(), name, oversize, true)
			return failure
		},
		"select": func() *Failure {
			_, failure := client.SelectManagedList(context.Background(), name, oversize)
			return failure
		},
		"unselect": func() *Failure {
			_, failure := client.UnselectManagedList(context.Background(), name, oversize)
			return failure
		},
	} {
		if failure := call(); failure == nil || failure.Kind != FailureLimit {
			t.Fatalf("%s: failure = %+v", label, failure)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("oversize must not reach Whistle: %v", fake.requests)
	}
}

func TestManagedListWriteRejectsInvalidNames(t *testing.T) {
	fake := newFakeRules()
	client := newTestClient(t, fake.handler(t))
	for _, name := range []string{"", DefaultListName, "bad\rgroup", "bad\nname", "bad\x00name"} {
		if _, failure := client.WriteManagedList(context.Background(), name, "x\n", true); failure == nil ||
			failure.Kind != FailureInvalid || failure.Reason != "MANAGED_LIST_NAME_INVALID" {
			t.Fatalf("name %q failure = %+v", name, failure)
		}
		if _, failure := client.MoveManagedListToTop(context.Background(), name); failure == nil ||
			failure.Kind != FailureInvalid {
			t.Fatalf("move name %q failure = %+v", name, failure)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("invalid names must not reach Whistle: %v", fake.requests)
	}
}

func TestMoveManagedListToTop(t *testing.T) {
	fake := newFakeRules()
	fake.writeBody("user-owned", "keep\n")
	fake.writeBody(ManagedSessionListName, "s\n")
	fake.writeBody(ManagedRecordActiveListName, "r\n")
	client := newTestClient(t, fake.handler(t))

	lists, failure := client.MoveManagedListToTop(context.Background(), ManagedRecordActiveListName)
	if failure != nil {
		t.Fatalf("MoveManagedListToTop: %v", failure)
	}
	if lists.Index(ManagedRecordActiveListName) != 1 {
		t.Fatalf("order = %v", lists.Order)
	}
	moveCalls := countRequests(fake.requests, "POST /cgi-bin/rules/move-top")
	if moveCalls != 1 {
		t.Fatalf("move-top calls = %d requests=%v", moveCalls, fake.requests)
	}

	// 已经在最前时不发写请求。
	if _, failure := client.MoveManagedListToTop(context.Background(), ManagedRecordActiveListName); failure != nil {
		t.Fatalf("second MoveManagedListToTop: %v", failure)
	}
	if calls := countRequests(fake.requests, "POST /cgi-bin/rules/move-top"); calls != 1 {
		t.Fatalf("idempotent move-top calls = %d", calls)
	}
}

func TestMoveManagedListBefore(t *testing.T) {
	fake := newFakeRules()
	fake.writeBody(ManagedSessionListName, "s\n")
	fake.writeBody(ManagedRecordActiveListName, "r\n")
	client := newTestClient(t, fake.handler(t))

	// Record 当前排在 Session 之后：必须移到它之前。
	lists, failure := client.MoveManagedListBefore(context.Background(), ManagedRecordActiveListName, ManagedSessionListName)
	if failure != nil {
		t.Fatalf("MoveManagedListBefore: %v", failure)
	}
	if lists.Index(ManagedRecordActiveListName) >= lists.Index(ManagedSessionListName) {
		t.Fatalf("order = %v", lists.Order)
	}
	if countRequests(fake.requests, "POST /cgi-bin/rules/move-to") != 1 {
		t.Fatalf("requests = %v", fake.requests)
	}

	// 已经满足时不发写请求。
	if _, failure := client.MoveManagedListBefore(context.Background(), ManagedRecordActiveListName, ManagedSessionListName); failure != nil {
		t.Fatalf("second MoveManagedListBefore: %v", failure)
	}
	if calls := countRequests(fake.requests, "POST /cgi-bin/rules/move-to"); calls != 1 {
		t.Fatalf("idempotent move-to calls = %d", calls)
	}

	// name 与 target 不存在时直接失败，不发请求。
	if _, failure := client.MoveManagedListBefore(context.Background(), "w2x-missing", ManagedSessionListName); failure == nil ||
		failure.Reason != "MANAGED_LIST_MISSING" {
		t.Fatalf("missing name failure = %+v", failure)
	}
	if _, failure := client.MoveManagedListBefore(context.Background(), ManagedRecordActiveListName, "w2x-missing"); failure == nil ||
		failure.Reason != "MANAGED_LIST_TARGET_MISSING" {
		t.Fatalf("missing target failure = %+v", failure)
	}
	if _, failure := client.MoveManagedListBefore(context.Background(), ManagedSessionListName, ManagedSessionListName); failure == nil ||
		failure.Reason != "MANAGED_LIST_MOVE_SAME_NAME" {
		t.Fatalf("same name failure = %+v", failure)
	}
	if calls := countRequests(fake.requests, "POST /cgi-bin/rules/move-to"); calls != 1 {
		t.Fatalf("failed preconditions must not write: %d", calls)
	}
}

func TestMoveManagedListTopRejectsMissingList(t *testing.T) {
	fake := newFakeRules()
	client := newTestClient(t, fake.handler(t))
	if _, failure := client.MoveManagedListToTop(context.Background(), ManagedSessionListName); failure == nil ||
		failure.Reason != "MANAGED_LIST_MISSING" || failure.Kind != FailureInvalid {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestManagedListMoveRejectedByWhistle(t *testing.T) {
	// ec:2 表示 Whistle 拒绝该移动（例如 list 在两次读之间消失），不能当成成功。
	fake := newFakeRules()
	fake.writeBody("user-owned", "keep\n")
	fake.writeBody(ManagedSessionListName, "s\n")
	client := newTestClient(t, func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/cgi-bin/rules/move-top" {
			writeJSON(t, response, `{"ec":2}`)
			return
		}
		fake.handle(t, response, request)
	})
	if _, failure := client.MoveManagedListToTop(context.Background(), ManagedSessionListName); failure == nil ||
		failure.Reason != "MANAGED_LIST_MOVE_REJECTED" {
		t.Fatalf("failure = %+v", failure)
	}
}

// countRequests 统计指定前缀的请求次数。
func countRequests(requests []string, prefix string) int {
	count := 0
	for _, request := range requests {
		if request == prefix {
			count++
		}
	}
	return count
}
