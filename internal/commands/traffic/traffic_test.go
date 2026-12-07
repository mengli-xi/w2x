package traffic

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
)

// 本文件是命令层的单测夹具。
//
// 全部假依赖只实现命令层声明的窄接口：单测因此完全离线（不探测 Session、不绑定端口、不需要真实
// Whistle），而“生产装配是否真的把依赖接上”由同文件的装配用例与 integration 用例分别证明。

const (
	fixtureSessionID   = "11111111-1111-4111-8111-111111111111"
	fixtureIncarnation = "22222222-2222-4222-8222-222222222222"
)

// result 是一次 CLI 调用的输出。
type result struct {
	code   int
	stdout string
	stderr string
}

// run 执行一次 CLI 调用。
func run(t *testing.T, ctx context.Context, spec cli.Spec, args ...string) result {
	t.Helper()
	return runInto(t, ctx, spec, &bytes.Buffer{}, args...)
}

// runInto 执行一次 CLI 调用并把 stdout 写进调用方提供的缓冲，便于观察扫描期间是否已有输出。
func runInto(t *testing.T, ctx context.Context, spec cli.Spec, stdout *bytes.Buffer, args ...string) result {
	t.Helper()
	var stderr bytes.Buffer
	code := cli.Run(ctx, cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: stdout,
		Stderr: &stderr,
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}, args, spec)
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// specWith 用假源组装命令树。
func specWith(reader Reader, limits Limits) cli.Spec {
	return specWithResolve(func(context.Context) (Reader, error) { return reader, nil }, limits)
}

// specWithResolve 用指定的解析函数组装命令树，便于断言 usage 错误不会解析依赖。
func specWithResolve(resolve func(context.Context) (Reader, error), limits Limits) cli.Spec {
	return specFor(Deps{Resolve: resolve, Limits: limits})
}

// specFor 用给定依赖组装命令树；search 与 detail 的用例共用同一份注册面。
func specFor(deps Deps) cli.Spec {
	return cli.Spec{Modules: Modules(deps), Groups: []cli.Group{Group()}}
}

// fakeScanner 是按给定顺序回调 capture 的假源。
type fakeScanner struct {
	captures []capture.Capture
	// result 是扫描统计事实的返回模板；source 缺省时由 fixtureSource 补齐。
	result source.ScanResult
	err    error
	// output 非 nil 时，每次回调后检查是否已经写出 item 帧：扫描完成前不能开始输出。
	output    *bytes.Buffer
	earlyEmit bool
	options   source.ScanOptions
	// calls 是扫描次数：命令不能为了凑 summary 再扫一遍缓存。
	calls int
}

// Read 实现 Reader；search 用例不会调用 detail 的按 ID 读取路径。
func (f *fakeScanner) Read(context.Context, string) (source.ReadResult, error) {
	return source.ReadResult{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"search test reader does not support detail reads", nil)
}

// Admit 实现 Reader；search 用例不会在 POST 前复核准入。
func (f *fakeScanner) Admit(context.Context) (source.Run, error) {
	return source.Run{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"search test reader does not support replay admission", nil)
}

// Scan 复刻源层的回调契约：回调出错时整体失败，不返回半段统计。
func (f *fakeScanner) Scan(ctx context.Context, options source.ScanOptions) (source.ScanResult, error) {
	f.calls++
	f.options = options
	if f.err != nil {
		return source.ScanResult{}, f.err
	}
	for _, record := range f.captures {
		if err := options.Visit(record); err != nil {
			return source.ScanResult{}, err
		}
		if f.output != nil && strings.Contains(f.output.String(), `"type":"item"`) {
			f.earlyEmit = true
		}
	}
	result := f.result
	if result.Source.SessionID == "" {
		result.Source = fixtureSource()
	}
	return result, nil
}

// fixtureSource 构造 source DTO。
func fixtureSource() source.Source {
	return source.Source{
		Kind:          source.KindWhistleCache,
		SessionID:     fixtureSessionID,
		SourceEpoch:   fixtureIncarnation,
		ReadStartedAt: "2026-11-04T00:00:00.000Z",
		ReadEndedAt:   "2026-11-04T00:00:02.000Z",
		Coverage: source.Coverage{
			Scope:       source.ScopeRetainedCache,
			Continuity:  source.ContinuityUnknown,
			ReasonCodes: []string{source.ReasonNoEvictionLedger},
		},
	}
}

// newCapture 构造一条完整、可过滤的 capture。
//
// startedAt 直接用规范化层的固定格式，这样排序断言检查的就是真实输出形状而不是另一套时间表示。
func newCapture(id, startedAt, rawURL string) capture.Capture {
	url := rawURL
	domain := "example.test"
	method := "GET"
	status := 200
	// endedAt 用规范化层的固定格式算出 startedAt + 10ms：durationMs 的断言因此检查的是真实的
	// 时间差，而不是另一套时间表示。
	started, err := time.Parse("2006-01-02T15:04:05.000Z", startedAt)
	if err != nil {
		panic("fixture startedAt must use the capture timestamp format: " + err.Error())
	}
	endedAt := started.Add(10 * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
	return capture.Capture{
		TrafficID:    id,
		URL:          &url,
		Domain:       &domain,
		Method:       &method,
		Status:       &status,
		StartedAt:    startedAt,
		EndedAt:      &endedAt,
		State:        capture.StateComplete,
		Completeness: capture.FreezeCompleteness(true, nil),
		Response: &capture.Message{
			Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{}},
			Body:    capture.Body{State: capture.BodyAbsent},
		},
	}
}

// withResponseBody 给 capture 挂上可读的响应正文（过滤与投影都用得到）。
func withResponseBody(record capture.Capture, body string) capture.Capture {
	total := len(body)
	record.Response.Body = capture.Body{
		State:       capture.BodyAvailable,
		Payload:     &capture.BodyPayload{Bytes: []byte(body), UTF8: true},
		StoredBytes: total,
		TotalBytes:  &total,
	}
	return record
}

// withUnavailableResponseBody 让响应正文不可读：过滤只能得到 unknown。
func withUnavailableResponseBody(record capture.Capture) capture.Capture {
	record.Response.Body = capture.Body{State: capture.BodyUnavailable}
	return record
}

// decodeJSONObject 解析一行 JSON 对象。
//
// 集成用例里也有一个 envelope 形状的 decodeEnvelope；两者都带 integration 标签编译时不能重名，
// 而这里要的是“任意 JSON 对象”（envelope、NDJSON 帧都可能是）。
func decodeJSONObject(t *testing.T, stdout string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &value); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, stdout)
	}
	return value
}

// errorCode 取出错误码。
//
// 命令开始前的失败（usage 与准入）按框架契约写 stderr；NDJSON 已经开始输出时才写 stdout 的唯一
// failed end。这里两种都接受，测试因此检查“错误码是什么”，而不是它落在哪个流。
func errorCode(t *testing.T, r result) string {
	t.Helper()
	for _, stream := range []string{r.stderr, r.stdout} {
		for _, line := range strings.Split(strings.TrimSpace(stream), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var value map[string]any
			if err := json.Unmarshal([]byte(line), &value); err != nil {
				continue
			}
			if typed, ok := value["error"].(map[string]any); ok {
				if code, _ := typed["code"].(string); code != "" {
					return code
				}
			}
		}
	}
	t.Fatalf("no error code in output: %+v", r)
	return ""
}

// collectionItems 取出 JSON 聚合的 data 数组。
func collectionItems(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	envelope := decodeJSONObject(t, stdout)
	raw, ok := envelope["data"].([]any)
	if !ok {
		t.Fatalf("data is not an array: %s", stdout)
	}
	items := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		item, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("item is not an object: %v", entry)
		}
		items = append(items, item)
	}
	return items
}

// summaryOf 返回最后一条 summary item。
func summaryOf(t *testing.T, stdout string) map[string]any {
	t.Helper()
	items := collectionItems(t, stdout)
	if len(items) == 0 {
		t.Fatalf("collection has no items: %s", stdout)
	}
	last := items[len(items)-1]
	if last["itemType"] != "summary" {
		t.Fatalf("last item is not a summary: %v", last)
	}
	summary, ok := last["summary"].(map[string]any)
	if !ok {
		t.Fatalf("summary is not an object: %v", last)
	}
	return summary
}

// ndjsonFrames 把 NDJSON 输出拆成解析后的帧。
func ndjsonFrames(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	frames := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		frames = append(frames, decodeJSONObject(t, line))
	}
	return frames
}

// summaryNumber 读取 summary 里的数字字段。
func summaryNumber(t *testing.T, summary map[string]any, key string) int {
	t.Helper()
	value, ok := summary[key].(float64)
	if !ok {
		t.Fatalf("summary.%s is not a number: %v", key, summary[key])
	}
	return int(value)
}

// trafficIDs 返回 traffic items 的 trafficId 顺序。
func trafficIDs(t *testing.T, stdout string) []string {
	t.Helper()
	items := collectionItems(t, stdout)
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item["itemType"] != "traffic" {
			continue
		}
		traffic, ok := item["traffic"].(map[string]any)
		if !ok {
			t.Fatalf("traffic is not an object: %v", item)
		}
		id, _ := traffic["trafficId"].(string)
		ids = append(ids, id)
	}
	return ids
}

// warningCodes 返回 envelope 的 warning code 列表。
func warningCodes(t *testing.T, stdout string) []string {
	t.Helper()
	envelope := decodeJSONObject(t, stdout)
	raw, _ := envelope["warnings"].([]any)
	codes := make([]string, 0, len(raw))
	for _, entry := range raw {
		warning, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		code, _ := warning["code"].(string)
		codes = append(codes, code)
	}
	return codes
}

// TestSearchOrdersMatchesByStartedAtDescending 校验 top-N 取最新匹配并按 startedAt 倒序输出。
func TestSearchOrdersMatchesByStartedAtDescending(t *testing.T) {
	scanner := &fakeScanner{
		captures: []capture.Capture{
			newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api?a"),
			newCapture("b", "2026-11-04T00:00:03.000Z", "https://example.test/api?b"),
			newCapture("c", "2026-11-04T00:00:02.000Z", "https://example.test/api?c"),
			newCapture("d", "2026-11-04T00:00:05.000Z", "https://example.test/other?d"),
			newCapture("e", "2026-11-04T00:00:04.000Z", "https://example.test/api?e"),
		},
		result: source.ScanResult{ReadBytes: 4096, Pages: 1, StopReason: source.StopEndBoundary},
	}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search", "/api?", "--limit", "2")
	if r.code != protocol.ExitOK || r.stderr != "" {
		t.Fatalf("search: %+v", r)
	}
	if ids := trafficIDs(t, r.stdout); strings.Join(ids, ",") != "e,b" {
		t.Fatalf("ids = %v", ids)
	}
	summary := summaryOf(t, r.stdout)
	if got := summaryNumber(t, summary, "scannedCount"); got != 5 {
		t.Fatalf("scannedCount = %d", got)
	}
	if got := summaryNumber(t, summary, "matchedCount"); got != 4 {
		t.Fatalf("matchedCount = %d", got)
	}
	if got := summaryNumber(t, summary, "returnedCount"); got != 2 {
		t.Fatalf("returnedCount = %d", got)
	}
	if summary["truncated"] != true {
		t.Fatalf("truncated = %v", summary["truncated"])
	}
	if got := summaryNumber(t, summary, "readBytes"); got != 4096 {
		t.Fatalf("readBytes = %d", got)
	}
}

// TestSearchTieBreaksByTrafficIDDescending 校验同一 startedAt 时按 trafficId 字典序降序。
func TestSearchTieBreaksByTrafficIDDescending(t *testing.T) {
	same := "2026-11-04T00:00:02.000Z"
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("aaa", same, "https://example.test/api"),
		newCapture("ccc", same, "https://example.test/api"),
		newCapture("bbb", same, "https://example.test/api"),
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search", "--limit", "2")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	if ids := trafficIDs(t, r.stdout); strings.Join(ids, ",") != "ccc,bbb" {
		t.Fatalf("ids = %v", ids)
	}
}

// TestSearchEmptyCacheStillReturnsSummary 校验零匹配时仍有一条 summary item。
func TestSearchEmptyCacheStillReturnsSummary(t *testing.T) {
	scanner := &fakeScanner{}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	items := collectionItems(t, r.stdout)
	if len(items) != 1 || items[0]["itemType"] != "summary" {
		t.Fatalf("items = %v", items)
	}
	summary := summaryOf(t, r.stdout)
	if summaryNumber(t, summary, "scannedCount") != 0 || summaryNumber(t, summary, "matchedCount") != 0 ||
		summaryNumber(t, summary, "returnedCount") != 0 || summary["truncated"] != false {
		t.Fatalf("summary = %v", summary)
	}
	if summary["completeness"].(map[string]any)["complete"] != true {
		t.Fatalf("summary completeness = %v", summary["completeness"])
	}
}

// TestSearchDuplicateRecordIsNotReportedTwice 校验分页边界重叠导致的重复记录只保留一份。
func TestSearchDuplicateRecordIsNotReportedTwice(t *testing.T) {
	record := newCapture("dup", "2026-11-04T00:00:02.000Z", "https://example.test/api")
	scanner := &fakeScanner{captures: []capture.Capture{record, record}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	if ids := trafficIDs(t, r.stdout); len(ids) != 1 {
		t.Fatalf("ids = %v", ids)
	}
}

// TestSearchLimitValidation 覆盖 `--limit` 的合法与非法输入。
func TestSearchLimitValidation(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	spec := specWith(scanner, Limits{})
	valid := []struct {
		args     []string
		returned int
	}{
		{args: nil, returned: 1},
		{args: []string{"--limit", "1"}, returned: 1},
		{args: []string{"--limit", "500"}, returned: 1},
	}
	for _, testCase := range valid {
		args := append([]string{"traffic", "search"}, testCase.args...)
		r := run(t, context.Background(), spec, args...)
		if r.code != protocol.ExitOK {
			t.Fatalf("%v: %+v", testCase.args, r)
		}
		if got := summaryNumber(t, summaryOf(t, r.stdout), "returnedCount"); got != testCase.returned {
			t.Fatalf("%v returned %d", testCase.args, got)
		}
	}
	for _, raw := range []string{"", "0", "-1", "007", "1.0", "501", " 50", "+50", "1e2", "abc"} {
		r := run(t, context.Background(), spec, "traffic", "search", "--limit", raw)
		if r.code != protocol.ExitUsage {
			t.Fatalf("--limit %q: %+v", raw, r)
		}
		if code := errorCode(t, r); code != protocol.CodeArgumentInvalid {
			t.Fatalf("--limit %q code = %s", raw, code)
		}
	}
}

// TestSearchCandidateRetainsOnlySelectedFields 锁住扫描期保留内存与 --select 相称。
//
// 默认只投影 summary 时，top-N 不能把两侧正文（每侧最多 3 MiB）留在进程里；选了正文时必须保留，
// 否则输出会缺字段。排序键与 warning 聚合用的标量事实不受裁剪影响。
func TestSearchCandidateRetainsOnlySelectedFields(t *testing.T) {
	record := completeCapture()
	big := strings.Repeat("x", 3<<20)
	request := availableMessage(big)
	response := availableMessage(big)
	record.Request = request
	record.Response = &response
	record.Tunnel = true
	record.Completeness = capture.FreezeCompleteness(false, []capture.Reason{capture.ReasonRequestBodyTruncated})

	summaryOnly := newSearchCandidate(record, []projection.Field{projection.FieldSummary})
	if summaryOnly.startedAt != record.StartedAt || summaryOnly.trafficID != record.TrafficID {
		t.Fatalf("order key = %q/%q", summaryOnly.startedAt, summaryOnly.trafficID)
	}
	size, err := projection.MeasureItem(summaryOnly.item)
	if err != nil {
		t.Fatalf("MeasureItem: %v", err)
	}
	if size > 8*1024 {
		t.Fatalf("summary-only candidate retains %d bytes", size)
	}
	if summaryOnly.item.Selected.Request != nil || summaryOnly.item.Selected.Response != nil {
		t.Fatalf("unselected bodies retained: %+v", summaryOnly.item.Selected)
	}
	// warning 聚合仍需要这些标量事实，裁剪不能把它们一起丢掉。
	if !summaryOnly.facts.Tunnel || summaryOnly.facts.Status == nil || *summaryOnly.facts.Status != 200 ||
		len(summaryOnly.facts.Completeness.Reasons) != 1 {
		t.Fatalf("warning facts = %+v", summaryOnly.facts)
	}

	withBody := newSearchCandidate(record, []projection.Field{projection.FieldReqBody})
	if withBody.item.Selected.Request == nil || withBody.item.Selected.Request.Body == nil ||
		withBody.item.Selected.Request.Body.Data == nil ||
		len(*withBody.item.Selected.Request.Body.Data) != len(big) {
		t.Fatalf("selected request body was dropped: %+v", withBody.item.Selected)
	}
}

// TestSearchRoundUnsupportedFirst 校验 `--round` 先于其它全部校验。
func TestSearchRoundUnsupportedFirst(t *testing.T) {
	resolved := 0
	spec := specWithResolve(func(context.Context) (Reader, error) {
		resolved++
		return &fakeScanner{}, nil
	}, Limits{})
	cases := [][]string{
		{"traffic", "search", "reqH:(", "--round", "1234", "--limit", "0", "--select", "bogus"},
		// 位置参数过多同样不能盖过 --round：Cobra 的 Args 错误会让 envelope 失去命令身份。
		{"traffic", "search", "alpha", "beta", "--round", "1234"},
	}
	for _, args := range cases {
		r := run(t, context.Background(), spec, args...)
		if r.code != protocol.ExitUsage {
			t.Fatalf("%v: %+v", args, r)
		}
		if code := errorCode(t, r); code != CodeRoundUnsupported {
			t.Fatalf("%v code = %s", args, code)
		}
		if envelope := decodeErrorEnvelope(t, r.stderr); envelope.Command.ID != "traffic.search" {
			t.Fatalf("%v command = %+v", args, envelope.Command)
		}
	}
	if resolved != 0 {
		t.Fatal("dependencies were resolved despite the usage error")
	}
}

// TestSearchUsageErrorsPrecedeAdmission 校验参数、select 与过滤语法错误都不会解析依赖。
func TestSearchUsageErrorsPrecedeAdmission(t *testing.T) {
	resolved := 0
	spec := specWithResolve(func(context.Context) (Reader, error) {
		resolved++
		return &fakeScanner{}, nil
	}, Limits{})
	cases := []struct {
		args []string
		code string
	}{
		{args: []string{"--limit", "0"}, code: protocol.CodeArgumentInvalid},
		{args: []string{"--select", "bogus"}, code: "PROJECTION_FIELD_UNKNOWN"},
		{args: []string{"m:post && reqH:("}, code: "FILTER_SYNTAX_INVALID"},
		{args: []string{"m:get,"}, code: "FILTER_SYNTAX_INVALID"},
		{args: []string{"s:50"}, code: "FILTER_SYNTAX_INVALID"},
		// 显式传空表达式不是“省略过滤”：省略才匹配全部，空串是语法错误。
		{args: []string{""}, code: "FILTER_SYNTAX_INVALID"},
		{args: []string{"host:example"}, code: "FILTER_FIELD_UNKNOWN"},
	}
	for _, testCase := range cases {
		args := append([]string{"traffic", "search"}, testCase.args...)
		r := run(t, context.Background(), spec, args...)
		if r.code != protocol.ExitUsage {
			t.Fatalf("%v: %+v", testCase.args, r)
		}
		if code := errorCode(t, r); code != testCase.code {
			t.Fatalf("%v code = %s", testCase.args, code)
		}
	}
	if resolved != 0 {
		t.Fatalf("dependencies were resolved %d times despite usage errors", resolved)
	}
}

// TestSearchPushdownAndCounts 校验下推事实进入 summary 与 ScanOptions，计数按实际求值统计。
func TestSearchPushdownAndCounts(t *testing.T) {
	captures := []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/alpha/one"),
		newCapture("b", "2026-11-04T00:00:02.000Z", "https://example.test/beta/two"),
		newCapture("c", "2026-11-04T00:00:03.000Z", "https://example.test/alpha/three"),
	}
	scanner := &fakeScanner{
		captures: captures,
		result:   source.ScanResult{ReadBytes: 1024, PushedDown: true, StopReason: source.StopScannedTail},
	}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search", "alpha")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	if !scanner.options.Pushdown.Applied || scanner.options.Pushdown.URL != "alpha" {
		t.Fatalf("pushdown = %+v", scanner.options.Pushdown)
	}
	if scanner.calls != 1 {
		t.Fatalf("scan calls = %d", scanner.calls)
	}
	summary := summaryOf(t, r.stdout)
	pushdown, ok := summary["pushdown"].(map[string]any)
	if !ok || pushdown["applied"] != true || pushdown["url"] != "alpha" || pushdown["field"] != "url" {
		t.Fatalf("summary.pushdown = %v", summary["pushdown"])
	}
	if pushdown["reason"] != nil {
		t.Fatalf("applied pushdown must not carry a reason: %v", pushdown["reason"])
	}
	if got := summaryNumber(t, summary, "scannedCount"); got != 3 {
		t.Fatalf("scannedCount = %d", got)
	}
	if got := summaryNumber(t, summary, "matchedCount"); got != 2 {
		t.Fatalf("matchedCount = %d", got)
	}

	// 没有过滤表达式时匹配全部，也不下推：reason 为 null，因为根本没有需要下推的条件。
	plain := &fakeScanner{captures: captures}
	r = run(t, context.Background(), specWith(plain, Limits{}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search without filter: %+v", r)
	}
	if plain.options.Pushdown.Applied {
		t.Fatalf("pushdown applied without a filter: %+v", plain.options.Pushdown)
	}
	summary = summaryOf(t, r.stdout)
	pushdown, _ = summary["pushdown"].(map[string]any)
	if pushdown["applied"] != false || pushdown["field"] != nil || pushdown["url"] != nil || pushdown["reason"] != nil {
		t.Fatalf("summary.pushdown = %v", summary["pushdown"])
	}
	if got := summaryNumber(t, summary, "matchedCount"); got != 3 {
		t.Fatalf("matchedCount = %d", got)
	}
}

// TestSearchPushdownRejectionReason 校验不下推时 summary 给出过滤器的闭合原因码。
func TestSearchPushdownRejectionReason(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search", "s:200 && resB:token")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	pushdown, _ := summaryOf(t, r.stdout)["pushdown"].(map[string]any)
	if pushdown["applied"] != false || pushdown["reason"] != "no-url-substring" {
		t.Fatalf("summary.pushdown = %v", pushdown)
	}
}

// TestSearchFilterTimeout 校验 5s 预算经 context 到达过滤器，超时如实报错且不输出部分结果。
func TestSearchFilterTimeout(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	r := run(t, expired, specWith(scanner, Limits{}), "traffic", "search", "s:200", "--format", "ndjson")
	if r.code != protocol.ExitFailure {
		t.Fatalf("search: %+v", r)
	}
	if code := errorCode(t, r); code != "FILTER_EVALUATION_TIMEOUT" {
		t.Fatalf("code = %s (%s)", code, r.stdout)
	}
	if frames := ndjsonFrames(t, r.stdout); len(frames) != 2 {
		// 只有 start 与唯一的 failed end：不能有 item 帧。
		t.Fatalf("frames = %v", frames)
	}
}

// TestSearchCancellation 校验取消映射到 CLI_COMMAND_CANCELLED。
func TestSearchCancellation(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	r := run(t, cancelled, specWith(scanner, Limits{}), "traffic", "search", "s:200")
	if r.code != protocol.ExitFailure {
		t.Fatalf("search: %+v", r)
	}
	if code := errorCode(t, r); code != protocol.CodeCancelled {
		t.Fatalf("code = %s", code)
	}
}

// TestSearchUnknownDiagnostics 校验 unknown 求值进入 filterDiagnostics 且不算匹配。
func TestSearchUnknownDiagnostics(t *testing.T) {
	unknownBody := withUnavailableResponseBody(
		newCapture("b", "2026-11-04T00:00:02.000Z", "https://example.test/api?b"))
	scanner := &fakeScanner{captures: []capture.Capture{
		withResponseBody(newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api?a"), "token-1"),
		unknownBody,
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search", "resB:token")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	summary := summaryOf(t, r.stdout)
	diagnostics, ok := summary["filterDiagnostics"].(map[string]any)
	if !ok {
		t.Fatalf("filterDiagnostics = %v", summary["filterDiagnostics"])
	}
	if got := int(diagnostics["unknownCount"].(float64)); got != 1 {
		t.Fatalf("unknownCount = %d", got)
	}
	byField, _ := diagnostics["unknownByField"].(map[string]any)
	if byField["res.body"] != float64(1) || len(byField) != 1 {
		t.Fatalf("unknownByField = %v", byField)
	}
	if got := summaryNumber(t, summary, "matchedCount"); got != 1 {
		t.Fatalf("matchedCount = %d", got)
	}
}

// TestSearchNoFilterHasEmptyDiagnostics 校验没有过滤器时诊断是空对象而不是 null。
func TestSearchNoFilterHasEmptyDiagnostics(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	diagnostics, _ := summaryOf(t, r.stdout)["filterDiagnostics"].(map[string]any)
	if diagnostics["unknownCount"] != float64(0) {
		t.Fatalf("unknownCount = %v", diagnostics["unknownCount"])
	}
	if byField, ok := diagnostics["unknownByField"].(map[string]any); !ok || len(byField) != 0 {
		t.Fatalf("unknownByField = %v", diagnostics["unknownByField"])
	}
}

// TestSearchItemLimitDegrades 校验单 item 超限按 WP2 规则降级，而不是让框架报 usage 错误。
func TestSearchItemLimitDegrades(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		withResponseBody(newCapture("big", "2026-11-04T00:00:01.000Z", "https://example.test/api"), strings.Repeat("x", 4096)),
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{MaxItemBytes: 512}),
		"traffic", "search", "--select", "res.body")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	items := collectionItems(t, r.stdout)
	if len(items) != 2 {
		t.Fatalf("items = %v", items)
	}
	traffic, _ := items[0]["traffic"].(map[string]any)
	selected, _ := traffic["selected"].(map[string]any)
	if len(selected) != 0 {
		t.Fatalf("degraded item selected = %v", selected)
	}
	completeness, _ := traffic["completeness"].(map[string]any)
	if completeness["complete"] != false {
		t.Fatalf("completeness = %v", completeness)
	}
	reasons, _ := completeness["reasons"].([]any)
	if len(reasons) != 1 || reasons[0] != string(capture.ReasonProjectionLimit) {
		t.Fatalf("reasons = %v", reasons)
	}
	if codes := warningCodes(t, r.stdout); strings.Join(codes, ",") != "TRAFFIC_PROJECTION_TRUNCATED" {
		t.Fatalf("warnings = %v", codes)
	}
	summary := summaryOf(t, r.stdout)
	if summary["completeness"].(map[string]any)["complete"] != false {
		t.Fatalf("summary completeness = %v", summary["completeness"])
	}
}

// TestSearchProjectionBudgetDegrades 校验保留投影合计超预算时，超出的条目降级为 projection-limit。
func TestSearchProjectionBudgetDegrades(t *testing.T) {
	captures := []capture.Capture{
		newCapture("a", "2026-11-04T00:00:03.000Z", "https://example.test/one"),
		newCapture("b", "2026-11-04T00:00:02.000Z", "https://example.test/two"),
		newCapture("c", "2026-11-04T00:00:01.000Z", "https://example.test/three"),
	}
	// 先量一条 item 的字节数，再给出“只装得下一条”的预算：预算值不写死，避免被结构体变化悄悄破坏。
	probe := &fakeScanner{captures: captures[:1]}
	probeRun := run(t, context.Background(), specWith(probe, Limits{}), "traffic", "search")
	probeItems := collectionItems(t, probeRun.stdout)
	itemBytes := len(mustMarshal(t, probeItems[0]))
	if len(probeItems) != 2 || itemBytes <= 0 {
		t.Fatalf("probe items = %d, bytes = %d", len(probeItems), itemBytes)
	}

	scanner := &fakeScanner{captures: captures}
	r := run(t, context.Background(),
		specWith(scanner, Limits{ProjectionBudgetBytes: itemBytes + itemBytes/2}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	items := collectionItems(t, r.stdout)
	degraded := 0
	for _, item := range items[:len(items)-1] {
		traffic, _ := item["traffic"].(map[string]any)
		if selected, _ := traffic["selected"].(map[string]any); len(selected) == 0 {
			degraded++
		}
	}
	if degraded != 2 {
		t.Fatalf("degraded = %d, items = %v", degraded, items)
	}
	if codes := warningCodes(t, r.stdout); strings.Join(codes, ",") != "TRAFFIC_PROJECTION_TRUNCATED" {
		t.Fatalf("warnings = %v", codes)
	}
	summary := summaryOf(t, r.stdout)
	if summary["completeness"].(map[string]any)["complete"] != false {
		t.Fatalf("summary completeness = %v", summary["completeness"])
	}
}

// TestSearchSummaryCompleteness 校验 summary 的 completeness 聚合保留项与覆盖面。
func TestSearchSummaryCompleteness(t *testing.T) {
	incomplete := withUnavailableResponseBody(
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"))
	incomplete.Completeness = capture.FreezeCompleteness(false, []capture.Reason{capture.ReasonBodyMissing})
	scanner := &fakeScanner{captures: []capture.Capture{incomplete}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	completeness, _ := summaryOf(t, r.stdout)["completeness"].(map[string]any)
	if completeness["complete"] != false {
		t.Fatalf("completeness = %v", completeness)
	}
	reasons, _ := completeness["reasons"].([]any)
	if len(reasons) != 1 || reasons[0] != string(capture.ReasonBodyMissing) {
		t.Fatalf("reasons = %v", reasons)
	}

	// 覆盖面有已知缺口：完整项也整体不完整，但没有具体字段损失，因此 reasons 为空。
	gapped := fixtureSource()
	gapped.Coverage.Continuity = source.ContinuityKnownGap
	gapped.Coverage.ReasonCodes = []string{source.ReasonNoEvictionLedger, source.ReasonScanPageBudget}
	scanner = &fakeScanner{
		captures: []capture.Capture{newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api")},
		result:   source.ScanResult{Source: gapped, StopReason: source.StopPageBudget},
	}
	r = run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	summary := summaryOf(t, r.stdout)
	completeness, _ = summary["completeness"].(map[string]any)
	if completeness["complete"] != false {
		t.Fatalf("completeness = %v", completeness)
	}
	if reasons, _ := completeness["reasons"].([]any); len(reasons) != 0 {
		t.Fatalf("reasons = %v", reasons)
	}
	sourceValue, _ := summary["source"].(map[string]any)
	coverage, _ := sourceValue["coverage"].(map[string]any)
	if coverage["continuity"] != "known-gap" {
		t.Fatalf("coverage = %v", coverage)
	}
}

// TestSearchSelectReplacesDefault 校验显式 --select 完全替代默认投影，并保序去重。
func TestSearchSelectReplacesDefault(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{}),
		"traffic", "search", "--select", "url", "--select", "url", "--select", "req.headers")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	traffic, _ := collectionItems(t, r.stdout)[0]["traffic"].(map[string]any)
	selected, _ := traffic["selected"].(map[string]any)
	if len(selected) != 2 {
		t.Fatalf("selected = %v", selected)
	}
	if _, ok := selected["summary"]; ok {
		t.Fatalf("default summary leaked into explicit selection: %v", selected)
	}
	if _, ok := selected["url"]; !ok {
		t.Fatalf("selected = %v", selected)
	}
	if _, ok := selected["request"]; !ok {
		t.Fatalf("selected = %v", selected)
	}
}

// TestSearchAdmissionErrorPropagates 校验准入失败整体失败、不输出 item。
func TestSearchAdmissionErrorPropagates(t *testing.T) {
	admission := protocol.NewError(protocol.CategoryOperational, source.CodeSessionNotRunning,
		"Traffic queries require a running Session", protocol.Object{"lifecycle": "stopped"})
	scanner := &fakeScanner{err: admission}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search")
	if r.code != protocol.ExitFailure {
		t.Fatalf("search: %+v", r)
	}
	if code := errorCode(t, r); code != source.CodeSessionNotRunning {
		t.Fatalf("code = %s", code)
	}
	if strings.Contains(r.stdout, `"itemType"`) {
		t.Fatalf("partial output on admission failure: %s", r.stdout)
	}
}

// TestSearchJSONShape 校验 JSON 聚合的形状与命令身份。
func TestSearchJSONShape(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
		newCapture("b", "2026-11-04T00:00:02.000Z", "https://example.test/api"),
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	envelope := decodeJSONObject(t, r.stdout)
	command, _ := envelope["command"].(map[string]any)
	if envelope["ok"] != true || command["id"] != "traffic.search" || command["dataVersion"] != float64(2) {
		t.Fatalf("envelope = %v", envelope)
	}
	meta, _ := envelope["meta"].(map[string]any)
	if meta["count"] != float64(3) || meta["partial"] != false {
		t.Fatalf("meta = %v", meta)
	}
	items := collectionItems(t, r.stdout)
	if items[0]["itemType"] != "traffic" || items[2]["itemType"] != "summary" {
		t.Fatalf("items = %v", items)
	}
	traffic, _ := items[0]["traffic"].(map[string]any)
	if traffic["trafficId"] != "b" || traffic["state"] != "complete" {
		t.Fatalf("traffic = %v", traffic)
	}
	sourceValue, _ := traffic["source"].(map[string]any)
	if sourceValue["kind"] != "whistle-cache" || sourceValue["sessionId"] != fixtureSessionID ||
		sourceValue["sourceEpoch"] != fixtureIncarnation {
		t.Fatalf("source = %v", sourceValue)
	}
	var summary searchSummary
	raw, err := json.Marshal(items[2]["summary"])
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if err := json.Unmarshal(raw, &summary); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if summary.ScannedCount != 2 || summary.MatchedCount != 2 || summary.ReturnedCount != 2 || summary.Truncated {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Source.Kind != source.KindWhistleCache || summary.Completeness.Complete != true {
		t.Fatalf("summary = %+v", summary)
	}
}

// TestSearchNDJSONFrames 校验 NDJSON 的帧序列：start、逐条 item、最终 end 帧携带 warning。
func TestSearchNDJSONFrames(t *testing.T) {
	output := &bytes.Buffer{}
	scanner := &fakeScanner{
		captures: []capture.Capture{
			newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
		},
		output: output,
	}
	r := runInto(t, context.Background(), specWith(scanner, Limits{}), output,
		"traffic", "search", "--format", "ndjson")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	frames := ndjsonFrames(t, r.stdout)
	types := make([]string, 0, len(frames))
	for _, frame := range frames {
		types = append(types, frame["type"].(string))
	}
	if strings.Join(types, ",") != "start,item,item,end" {
		t.Fatalf("frames = %v", types)
	}
	if scanner.earlyEmit {
		t.Fatal("an item frame was written before the scan finished")
	}
	if frames[1]["index"] != float64(0) || frames[2]["index"] != float64(1) {
		t.Fatalf("indexes = %v, %v", frames[1]["index"], frames[2]["index"])
	}
	data, _ := frames[2]["data"].(map[string]any)
	if data["itemType"] != "summary" {
		t.Fatalf("second item = %v", data)
	}
	meta, _ := frames[3]["meta"].(map[string]any)
	if frames[3]["ok"] != true || meta["count"] != float64(2) || meta["itemStreamComplete"] != true {
		t.Fatalf("end = %v", frames[3])
	}
}

// TestSearchTextShape 校验 text 输出的稳定快照。
func TestSearchTextShape(t *testing.T) {
	scanner := &fakeScanner{
		captures: []capture.Capture{
			newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
		},
		result: source.ScanResult{ReadBytes: 2048},
	}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search", "--format", "text")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	want := strings.Join([]string{
		"Traffic: a",
		"State: complete",
		"Source: whistle-cache " + fixtureSessionID + " " + fixtureIncarnation,
		"summary:",
		"{",
		`  "method": "GET",`,
		`  "url": "https://example.test/api",`,
		`  "status": 200,`,
		`  "clientIp": null,`,
		`  "startedAt": "2026-11-04T00:00:01.000Z",`,
		`  "endedAt": "2026-11-04T00:00:01.010Z",`,
		`  "durationMs": 10`,
		"}",
		"Completeness: complete",
		"Summary: 1/1 matching items returned",
		"Scanned: 1",
		"Truncated: false",
		"Pushdown: not applied",
		"Read bytes: 2048",
		"Source: whistle-cache " + fixtureSessionID + " " + fixtureIncarnation,
		"Coverage: retained-cache continuity=unknown reasons=no-eviction-ledger",
		"Completeness: complete",
		"Filter diagnostics: unknown=0",
		"",
	}, "\n")
	if r.stdout != want {
		t.Fatalf("text output:\n%s\nwant:\n%s", r.stdout, want)
	}
}

// TestSearchTextPushdownAndReasons 覆盖 text 的下推与原因渲染。
func TestSearchTextPushdownAndReasons(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/alpha"),
	}}
	r := run(t, context.Background(), specWith(scanner, Limits{}),
		"traffic", "search", "/alpha", "--format", "text")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	if !strings.Contains(r.stdout, `Pushdown: applied field=url url="/alpha"`) {
		t.Fatalf("text output:\n%s", r.stdout)
	}
	rejected := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/alpha"),
	}}
	r = run(t, context.Background(), specWith(rejected, Limits{}),
		"traffic", "search", "m:get", "--format", "text")
	if !strings.Contains(r.stdout, "Pushdown: not applied (no-url-substring)") {
		t.Fatalf("text output:\n%s", r.stdout)
	}
}

// TestSearchRerunArguments 校验聚合超限 hint 只回放本次显式输入。
func TestSearchRerunArguments(t *testing.T) {
	cmd := &cobra.Command{}
	var selectRaw []string
	var limitRaw string
	cmd.Flags().StringArrayVar(&selectRaw, "select", nil, "")
	cmd.Flags().StringVar(&limitRaw, "limit", "50", "")
	if err := cmd.Flags().Parse([]string{"--select", "url", "--select", "res.body", "--limit", "5"}); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	got := rerunArguments([]string{"/alpha"}, cmd, selectRaw, limitRaw)
	want := []string{"/alpha", "--select", "url", "--select", "res.body", "--limit", "5"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("rerun = %v", got)
	}

	bare := &cobra.Command{}
	var bareSelect []string
	var bareLimit string
	bare.Flags().StringArrayVar(&bareSelect, "select", nil, "")
	bare.Flags().StringVar(&bareLimit, "limit", "50", "")
	if err := bare.Flags().Parse(nil); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	if got := rerunArguments(nil, bare, bareSelect, bareLimit); len(got) != 0 {
		t.Fatalf("rerun = %v", got)
	}
}

// TestDefaultLimitsMatchContracts 固定默认预算：契约值不能被悄悄改小。
func TestDefaultLimitsMatchContracts(t *testing.T) {
	limits := DefaultLimits()
	if SearchFilterBudget != 5*time.Second {
		t.Fatalf("filter budget constant = %v", SearchFilterBudget)
	}
	if limits.FilterBudget != SearchFilterBudget {
		t.Fatalf("filter budget = %v", limits.FilterBudget)
	}
	if limits.MaxItemBytes != 16*1024*1024 {
		t.Fatalf("max item bytes = %d", limits.MaxItemBytes)
	}
	if limits.ProjectionBudgetBytes != 64*1024*1024-SearchSummaryReserveBytes {
		t.Fatalf("projection budget = %d", limits.ProjectionBudgetBytes)
	}
	if SearchMaxItems != 501 {
		t.Fatalf("max items = %d", SearchMaxItems)
	}
	if searchCollection.MaxItems != SearchMaxItems || searchCollection.MaxBytes != SearchMaxCollectionBytes {
		t.Fatalf("collection policy = %+v", searchCollection)
	}
}

// TestSearchModuleRejectsUnknownArguments 校验多余位置参数与未知选项是 usage 错误。
func TestSearchModuleRejectsUnknownArguments(t *testing.T) {
	spec := specWith(&fakeScanner{}, Limits{})
	if r := run(t, context.Background(), spec, "traffic", "search", "a", "b"); r.code != protocol.ExitUsage {
		t.Fatalf("two positionals: %+v", r)
	}
	if r := run(t, context.Background(), spec, "traffic", "search", "--bogus"); r.code != protocol.ExitUsage {
		t.Fatalf("unknown option: %+v", r)
	}
}

// mustMarshal 返回 JSON 文本长度（用于构造预算断言）。
func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return encoded
}
