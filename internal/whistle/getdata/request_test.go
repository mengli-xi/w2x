package getdata

import (
	"errors"
	"strings"
	"testing"
)

func TestNewDiscoverRequestValidation(t *testing.T) {
	longCursor := strings.Repeat("a", maxIdentifierBytes+1)
	validFilter := &Filter{URL: "/api", HeaderName: "x-token", HeaderValue: "abc", IP: "127.0.0.1"}
	cases := []struct {
		name    string
		cursor  string
		count   int
		filter  *Filter
		wantErr bool
		path    string
	}{
		{name: "valid", cursor: "0", count: 1},
		{name: "valid max count", cursor: "100-001", count: 100},
		{name: "valid filter", cursor: "0", count: 10, filter: validFilter},
		{name: "empty cursor", cursor: "", count: 1, wantErr: true, path: "$.cursor"},
		{name: "leading dash cursor", cursor: "-1", count: 1, wantErr: true, path: "$.cursor"},
		{name: "long cursor", cursor: longCursor, count: 1, wantErr: true, path: "$.cursor"},
		{name: "control char cursor", cursor: "a\nb", count: 1, wantErr: true, path: "$.cursor"},
		{name: "zero count", cursor: "0", count: 0, wantErr: true, path: "$.count"},
		{name: "too large count", cursor: "0", count: 101, wantErr: true, path: "$.count"},
		{name: "header value without name", cursor: "0", count: 1, filter: &Filter{HeaderValue: "v"}, wantErr: true, path: "$.filter.name"},
		{name: "long url filter", cursor: "0", count: 1, filter: &Filter{URL: strings.Repeat("u", maxFilterURLBytes+1)}, wantErr: true, path: "$.filter.url"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := NewDiscoverRequest(testCase.cursor, testCase.count, testCase.filter)
			if testCase.wantErr {
				assertError(t, err, ReasonRequestInvalid, testCase.path)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestDiscoverRequestQuery(t *testing.T) {
	request, err := NewDiscoverRequest("cursor-1", 25, &Filter{
		URL:         "/api",
		HeaderName:  "x-token",
		HeaderValue: "secret",
		IP:          "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	values := request.query()
	assertQuery(t, values, "startTime", "cursor-1")
	assertQuery(t, values, "startSvrLogTime", "-3")
	assertQuery(t, values, "count", "25")
	assertQuery(t, values, "url", "/api")
	assertQuery(t, values, "name", "x-token")
	assertQuery(t, values, "value", "secret")
	assertQuery(t, values, "ip", "127.0.0.1")
	if values.Has("ids") || values.Has("composerReqId") {
		t.Fatalf("discover must not carry ids/composerReqId: %v", values)
	}

	noFilter, err := NewDiscoverRequest("0", 10, nil)
	if err != nil {
		t.Fatalf("construct without filter: %v", err)
	}
	values = noFilter.query()
	assertQuery(t, values, "startSvrLogTime", "-3")
	for _, key := range []string{"url", "name", "value", "ip"} {
		if values.Has(key) {
			t.Fatalf("unexpected %s in query: %v", key, values)
		}
	}
}

func TestNewRefreshRequestValidation(t *testing.T) {
	tooMany := make([]string, MaxRefreshIDs+1)
	for index := range tooMany {
		tooMany[index] = "100-" + strings.Repeat("0", index%3+1)
	}
	cases := []struct {
		name     string
		ids      []string
		statuses []string
		path     string
	}{
		{name: "empty ids", ids: nil, path: "$.ids"},
		{name: "too many ids", ids: tooMany, path: "$.ids"},
		{name: "duplicate ids", ids: []string{"a-1", "a-1"}, path: "$.ids"},
		{name: "comma in id", ids: []string{"a-1,b-2"}, path: "$.ids"},
		{name: "empty id", ids: []string{""}, path: "$.ids"},
		{name: "leading dash id", ids: []string{"-1"}, path: "$.ids"},
		{name: "status length mismatch", ids: []string{"a-1"}, statuses: []string{"0-0", "0-0"}, path: "$.status"},
		{name: "bad status", ids: []string{"a-1"}, statuses: []string{"x-y"}, path: "$.status"},
		{name: "status with extra dash", ids: []string{"a-1"}, statuses: []string{"0-0-0"}, path: "$.status"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := NewRefreshRequest(testCase.ids, testCase.statuses)
			assertError(t, err, ReasonRequestInvalid, testCase.path)
		})
	}

	valid, err := NewRefreshRequest([]string{"a-1", "b-2"}, []string{"0-0", "-4"})
	if err != nil {
		t.Fatalf("valid statuses rejected: %v", err)
	}
	if valid.Kind() != KindRefresh {
		t.Fatalf("kind = %q", valid.Kind())
	}
}

func TestRefreshRequestQuery(t *testing.T) {
	request, err := NewRefreshRequest([]string{"a-1", "b-2"}, []string{"0-4", "-0"})
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	values := request.query()
	assertQuery(t, values, "startTime", "-1")
	assertQuery(t, values, "startSvrLogTime", "-3")
	assertQuery(t, values, "ids", "a-1,b-2")
	assertQuery(t, values, "status", "0-4,-0")
	if values.Has("count") || values.Has("composerReqId") {
		t.Fatalf("refresh must not carry count/composerReqId: %v", values)
	}

	plain, err := NewRefreshRequest([]string{"a-1"}, nil)
	if err != nil {
		t.Fatalf("construct without status: %v", err)
	}
	if plain.query().Has("status") {
		t.Fatalf("status should be omitted when not provided: %v", plain.query())
	}
}

func TestEndProbeRequestQuery(t *testing.T) {
	values := NewEndProbeRequest().query()
	assertQuery(t, values, "startTime", "0")
	assertQuery(t, values, "startSvrLogTime", "-3")
	assertQuery(t, values, "count", "0")
	for _, key := range []string{"ids", "status", "composerReqId"} {
		if values.Has(key) {
			t.Fatalf("end probe must not carry %s: %v", key, values)
		}
	}
}

func TestNewComposerTimeRequest(t *testing.T) {
	request, err := NewComposerTimeRequest("100-001")
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	values := request.query()
	assertQuery(t, values, "startTime", "-1")
	assertQuery(t, values, "startSvrLogTime", "-3")
	assertQuery(t, values, "composerReqId", "100-001")
	for _, key := range []string{"count", "ids", "status"} {
		if values.Has(key) {
			t.Fatalf("composer probe must not carry %s: %v", key, values)
		}
	}

	for _, invalid := range []string{"", "-1", "a,b"} {
		if _, err := NewComposerTimeRequest(invalid); err == nil {
			t.Fatalf("composerReqId %q should be rejected", invalid)
		}
	}
}

// TestComposerWithoutStartTimeIsRejected 验证结构体字面量也绕不过安全前提：
// composerReqId 只能和 startTime=-1 同时出现，否则 Whistle 会带回最近请求与正文。
func TestComposerWithoutStartTimeIsRejected(t *testing.T) {
	request := Request{kind: KindComposerTime, composerID: "100-001"}
	err := request.validate()
	assertError(t, err, ReasonRequestInvalid, "$.composerReqId")

	request.cursor = "0"
	err = request.validate()
	assertError(t, err, ReasonRequestInvalid, "$.composerReqId")

	request.cursor = "-1"
	if err := request.validate(); err != nil {
		t.Fatalf("valid composer request rejected: %v", err)
	}
}

func TestRequestKindInvariants(t *testing.T) {
	cases := []struct {
		name    string
		request Request
		path    string
	}{
		{name: "zero request", request: Request{}, path: "$"},
		{name: "discover with ids", request: Request{kind: KindDiscover, cursor: "0", count: 1, ids: []string{"a"}}, path: "$"},
		{name: "refresh with cursor 0", request: Request{kind: KindRefresh, cursor: "0", ids: []string{"a"}}, path: "$"},
		{name: "refresh with filter", request: Request{kind: KindRefresh, cursor: "-1", ids: []string{"a"}, filter: &Filter{URL: "/x"}}, path: "$"},
		{name: "end probe with count", request: Request{kind: KindEndProbe, cursor: "0", count: 1}, path: "$"},
		{name: "composer with ids", request: Request{kind: KindComposerTime, cursor: "-1", composerID: "a", ids: []string{"b"}}, path: "$.composerReqId"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			assertError(t, testCase.request.validate(), ReasonRequestInvalid, testCase.path)
		})
	}
}

func TestErrorCodeAndDetails(t *testing.T) {
	err := newError(ReasonResponseInvalid, "$.data.newIds")
	if err.Code() != "WHISTLE_GET_DATA_RESPONSE_INVALID" {
		t.Fatalf("code = %q", err.Code())
	}
	details := err.Details()
	if len(details) != 2 || details["reason"] != "response-invalid" || details["path"] != "$.data.newIds" {
		t.Fatalf("details = %v", details)
	}
	if strings.Contains(err.Error(), "http://") || strings.Contains(err.Error(), "100-001") {
		t.Fatalf("error text leaks request data: %v", err)
	}
	if !errors.Is(err, err) {
		t.Fatalf("error identity broken")
	}
	if err.HTTPStatus() != 0 {
		t.Fatalf("unexpected http status: %d", err.HTTPStatus())
	}
}

func assertError(t *testing.T, err error, reason Reason, path string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s at %s, got nil", reason, path)
	}
	var getDataErr *Error
	if !errors.As(err, &getDataErr) {
		t.Fatalf("expected *Error, got %T: %v", err, err)
	}
	if getDataErr.Reason() != reason {
		t.Fatalf("reason = %q, want %q (%v)", getDataErr.Reason(), reason, getDataErr)
	}
	if getDataErr.Path() != path {
		t.Fatalf("path = %q, want %q (%v)", getDataErr.Path(), path, getDataErr)
	}
}

func assertQuery(t *testing.T, values map[string][]string, key, want string) {
	t.Helper()
	got := values[key]
	if len(got) != 1 || got[0] != want {
		t.Fatalf("query %s = %v, want %q", key, got, want)
	}
}

// TestAnchoredDiscoverRequestQuery 断言“发现 + 锚点核对”的 query 形状。
//
// 形状照抄探针 TestProbeWaitDiscoveryAnchor 的 probeWaitPageQuery：startSvrLogTime=-3、
// startTime=<cursor>、count=<N>、url=<下推过滤>、composerReqId=<anchor>，不带 ids/status
// （契约 §15.1 的实测请求；§15.2 证明 ids+status 与发现混用会让同一 ID 被 status 版本覆盖）。
func TestAnchoredDiscoverRequestQuery(t *testing.T) {
	request, err := NewAnchoredDiscoverRequest("100-001", 25, &Filter{URL: "/api"}, "100-001")
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	if request.Kind() != KindDiscover {
		t.Fatalf("kind = %q, want discover（锚点核对不改变发现语义）", request.Kind())
	}
	if request.Anchor() != "100-001" || request.Cursor() != "100-001" {
		t.Fatalf("anchor = %q, cursor = %q", request.Anchor(), request.Cursor())
	}
	values := request.query()
	assertQuery(t, values, "startTime", "100-001")
	assertQuery(t, values, "startSvrLogTime", "-3")
	assertQuery(t, values, "count", "25")
	assertQuery(t, values, "url", "/api")
	assertQuery(t, values, "composerReqId", "100-001")
	for _, key := range []string{"ids", "status"} {
		if values.Has(key) {
			t.Fatalf("anchored discover must not carry %s: %v", key, values)
		}
	}

	// 锚点不需要等于 cursor：cursor 可以是 endId，锚点是最近见过的真实 ID（ADR 0019 R31）。
	reanchor, err := NewAnchoredDiscoverRequest("100-009", 10, nil, "100-005")
	if err != nil {
		t.Fatalf("construct re-anchor: %v", err)
	}
	values = reanchor.query()
	assertQuery(t, values, "startTime", "100-009")
	assertQuery(t, values, "composerReqId", "100-005")
	if values.Has("url") || values.Has("name") || values.Has("ip") {
		t.Fatalf("unexpected pushdown without filter: %v", values)
	}

	// 普通发现永远不带 composerReqId。
	plain, err := NewDiscoverRequest("100-001", 10, nil)
	if err != nil {
		t.Fatalf("construct plain: %v", err)
	}
	if plain.query().Has("composerReqId") || plain.Anchor() != "" {
		t.Fatalf("plain discover must not carry composerReqId: %v", plain.query())
	}
}

func TestNewAnchoredDiscoverRequestValidation(t *testing.T) {
	longAnchor := strings.Repeat("a", maxIdentifierBytes+1)
	cases := []struct {
		name    string
		cursor  string
		count   int
		filter  *Filter
		anchor  string
		wantErr bool
		path    string
	}{
		{name: "valid", cursor: "100-001", count: 1, anchor: "100-001"},
		{name: "valid re-anchor", cursor: "100-009", count: 100, anchor: "100-005"},
		{name: "valid with filter", cursor: "100-001", count: 10, filter: &Filter{URL: "/api"}, anchor: "100-001"},
		{name: "empty anchor", cursor: "100-001", count: 1, wantErr: true, path: "$.anchor"},
		// InitialCursor 没有对应的真实记录：带上锚点只会被上游当成未知 ID，把“还没建立锚点”
		// 误判成“锚点已被淘汰”。
		{name: "initial cursor with anchor", cursor: InitialCursor, count: 1, anchor: InitialCursor, wantErr: true, path: "$.anchor"},
		{name: "leading dash anchor", cursor: "100-001", count: 1, anchor: "-1", wantErr: true, path: "$.anchor"},
		{name: "comma anchor", cursor: "100-001", count: 1, anchor: "100-001,100-002", wantErr: true, path: "$.anchor"},
		{name: "long anchor", cursor: "100-001", count: 1, anchor: longAnchor, wantErr: true, path: "$.anchor"},
		{name: "control char anchor", cursor: "100-001", count: 1, anchor: "100-0\n01", wantErr: true, path: "$.anchor"},
		{name: "invalid cursor", cursor: "-1", count: 1, anchor: "100-001", wantErr: true, path: "$.cursor"},
		{name: "zero count", cursor: "100-001", count: 0, anchor: "100-001", wantErr: true, path: "$.count"},
		{name: "too large count", cursor: "100-001", count: 101, anchor: "100-001", wantErr: true, path: "$.count"},
		{name: "header value without name", cursor: "100-001", count: 1, filter: &Filter{HeaderValue: "v"}, anchor: "100-001", wantErr: true, path: "$.filter.name"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := NewAnchoredDiscoverRequest(testCase.cursor, testCase.count, testCase.filter, testCase.anchor)
			if testCase.wantErr {
				assertError(t, err, ReasonRequestInvalid, testCase.path)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// TestDiscoverCannotCarryIDsStatus 验证 C2（契约 §15.2）：发现与 ids+status 不能出现在同一个
// 请求里。status 版本会覆盖同一 ID 的完整版本，响应里没有任何字段能区分，所以这条组合在
// 构造期（以及结构体字面量）就必须失败，不能靠调用方自觉。
func TestDiscoverCannotCarryIDsStatus(t *testing.T) {
	// 构造入口没有 ids/status 参数：能表示“发现”的两种请求都不接受它们。
	// 这里用结构体字面量绕过构造函数，确认运行期的二次校验仍然拒绝。
	literal := Request{
		kind:     KindDiscover,
		cursor:   "100-001",
		count:    10,
		ids:      []string{"100-002"},
		statuses: []string{"0-0"},
	}
	assertError(t, literal.validate(), ReasonRequestInvalid, "$")

	literalWithAnchor := literal
	literalWithAnchor.composerID = "100-001"
	assertError(t, literalWithAnchor.validate(), ReasonRequestInvalid, "$")

	// ids/status 只属于刷新，且刷新请求的 startTime 固定 -1、不带游标发现。
	refresh, err := NewRefreshRequest([]string{"100-002"}, []string{"0-0"})
	if err != nil {
		t.Fatalf("construct refresh: %v", err)
	}
	if refresh.Cursor() != "-1" || refresh.query().Has("count") {
		t.Fatalf("refresh shape = %v", refresh.query())
	}
	if refresh.Anchor() != "" {
		t.Fatalf("refresh must not report an anchor: %q", refresh.Anchor())
	}
}
