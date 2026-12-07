package checkpoint4

// 本文件是采集正确性 harness 的离线测试辅助：构造“理想投影”与假 ResponseWriter。
//
// 它只在测试里使用，不进入产品路径。理想投影按账本期望生成，用于正向用例；负向用例在它上面改一个
// 字段，断言比较器必须报出来。

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"time"
	"unicode/utf8"
)

// jsonRawMessage 与 jsonRaw 让负向用例构造 metadata issue，不必在测试里重复 import。
type jsonRawMessage = json.RawMessage

// jsonRaw 返回原始 JSON。
func jsonRaw(value string) jsonRawMessage { return jsonRawMessage(value) }

// correctnessTestOrigin 是离线测试使用的 fixture 前缀。
const correctnessTestOrigin = "http://127.0.0.1:9999"

// correctnessTestCorpus 返回补齐绝对 URL 的完整语料。
func correctnessTestCorpus() []CorrectnessCase {
	cases := BuildCorrectnessCorpus("run01", "corpus")
	for index := range cases {
		cases[index].Absolute = cases[index].AbsoluteURL(correctnessTestOrigin)
	}
	return cases
}

// correctnessTestBatch 返回补齐绝对 URL 的批量请求。
func correctnessTestBatch(batch string, count int) []CorrectnessCase {
	cases := BuildCorrectnessBatch("run01", batch, count, correctnessBulkShapes())
	for index := range cases {
		cases[index].Absolute = cases[index].AbsoluteURL(correctnessTestOrigin)
	}
	return cases
}

// correctnessTestHeaders 把账本头转换成投影块。
func correctnessTestHeaders(headers []CorrectnessHeader) *correctnessHeadersView {
	entries := make([]correctnessHeaderEntryView, 0, len(headers))
	for _, header := range headers {
		entries = append(entries, correctnessHeaderEntryView{
			Name:         lowerASCII(header.Name),
			OriginalName: header.Name,
			Value:        header.Value,
		})
	}
	return &correctnessHeadersView{
		Headers:  correctnessHeaderBlockView{State: "available", Entries: entries, Truncated: false},
		Trailers: correctnessHeaderBlockView{State: "unavailable", Entries: []correctnessHeaderEntryView{}},
	}
}

// lowerASCII 只处理测试里的 header 名（都是 ASCII）。
func lowerASCII(value string) string {
	out := []byte(value)
	for index, char := range out {
		if char >= 'A' && char <= 'Z' {
			out[index] = char + ('a' - 'A')
		}
	}
	return string(out)
}

// correctnessTestBody 按一个分支构造正文投影。
func correctnessTestBody(alternative CorrectnessBodyAlternative) *correctnessBodyView {
	switch alternative.State {
	case "available", "empty":
		body := alternative.Bytes
		encoding := "base64"
		data := base64.StdEncoding.EncodeToString(body)
		if utf8.Valid(body) {
			encoding = "utf8"
			data = string(body)
		}
		total := len(body)
		return &correctnessBodyView{
			State: alternative.State, Encoding: &encoding, Data: &data,
			StoredBytes: len(body), TotalBytes: &total,
		}
	case "unavailable", "invalid-base64", "truncated", "absent":
		return &correctnessBodyView{State: alternative.State}
	default:
		return &correctnessBodyView{State: alternative.State}
	}
}

// correctnessTestDetail 构造一条“理想”的 detail 投影（取每个期望的第一个分支）。
func correctnessTestDetail(c CorrectnessCase) correctnessDetailView {
	request := c.ExpectRequest.Alternatives[0]
	response := c.ExpectResponse.Alternatives[0]
	view := correctnessDetailView{TrafficID: "tid-" + c.ID, State: c.ExpectState.State}
	view.Selected.Summary = &correctnessSummaryView{
		Method: stringPointerIfNotEmpty(c.Method),
		URL:    stringPointerIfNotEmpty(c.IDURL()),
		Status: intPointer(c.ExpectStatus),
	}
	view.Selected.Request = &correctnessMessageView{
		Headers: correctnessTestHeaders(c.RequestHeaders),
		Body:    correctnessTestBody(request),
	}
	view.Selected.Response = &correctnessMessageView{
		Headers: correctnessTestHeaders(c.Response.Headers),
		Body:    correctnessTestBody(response),
	}
	reasons := append([]string(nil), c.ExpectState.RequiredReasons...)
	for _, branch := range []CorrectnessBodyAlternative{request, response} {
		if branch.Reason != "" {
			reasons = appendUnique(reasons, branch.Reason)
		}
	}
	view.Completeness.Reasons = reasons
	view.Completeness.Complete = view.State == "complete" && len(reasons) == 0
	return view
}

// intPointer 返回 int 指针。
func intPointer(value int) *int { return &value }

// correctnessTestSearchView 构造理想的批量 search 输出。
func correctnessTestSearchView(cases []CorrectnessCase, limit int) correctnessSearchView {
	view := correctnessSearchView{}
	for _, item := range cases {
		reasons := append([]string(nil), item.ExpectState.RequiredReasons...)
		// 理想投影取每个期望的第一个分支（uncertain 时是 empty 分支），因此只带该分支的 reason。
		for _, alternative := range []CorrectnessBodyAlternative{
			item.ExpectRequest.Alternatives[0], item.ExpectResponse.Alternatives[0],
		} {
			if alternative.Reason != "" {
				reasons = appendUnique(reasons, alternative.Reason)
			}
		}
		view.Items = append(view.Items, correctnessSearchItemView{
			ItemType:  "traffic",
			TrafficID: "tid-" + item.ID,
			State:     item.ExpectState.State,
			Completeness: struct {
				Complete bool     `json:"complete"`
				Reasons  []string `json:"reasons"`
			}{Complete: item.ExpectState.State == "complete" && len(reasons) == 0, Reasons: reasons},
			Summary: &correctnessSummaryView{
				Method: stringPointerIfNotEmpty(item.Method),
				URL:    stringPointerIfNotEmpty(item.Absolute),
				Status: intPointer(item.ExpectStatus),
			},
		})
	}
	view.Summary.MatchedCount = len(cases)
	view.Summary.ReturnedCount = len(cases)
	if view.Summary.ReturnedCount > limit {
		view.Summary.ReturnedCount = limit
		view.Items = view.Items[:limit]
	}
	view.Summary.ScannedCount = len(cases)
	view.Summary.Truncated = len(cases) > limit
	view.Summary.Pushdown.Applied = true
	field := "url"
	needle := "run01"
	view.Summary.Pushdown.Field = &field
	view.Summary.Pushdown.URL = &needle
	view.Summary.ReadBytes = 1024
	view.Summary.Source.Kind = "whistle-cache"
	view.Summary.Source.SessionID = "session-1"
	view.Summary.Source.SourceEpoch = "incarnation-1"
	view.Summary.Source.Coverage.Scope = "retained-cache"
	view.Summary.Source.Coverage.Continuity = "unknown"
	view.Summary.Source.Coverage.ReasonCodes = []string{"no-eviction-ledger"}
	view.Summary.Completeness.Complete = true
	return view
}

// correctnessTestSingleSearch 构造按 ID 搜索的理想输出。
func correctnessTestSingleSearch(c CorrectnessCase) correctnessSearchView {
	view := correctnessTestSearchView([]CorrectnessCase{c}, 50)
	return view
}

// ---------------------------------------------------------------------------
// 假 ResponseWriter
// ---------------------------------------------------------------------------

// correctnessTestConn 是 Hijack 用的内存连接。
type correctnessTestConn struct {
	bytes.Buffer
	closed bool
}

// Read 返回 EOF（handler 不会读回）。
func (c *correctnessTestConn) Read(_ []byte) (int, error) { return 0, nil }

// Close 记录关闭。
func (c *correctnessTestConn) Close() error { c.closed = true; return nil }

// LocalAddr 返回固定地址。
func (c *correctnessTestConn) LocalAddr() net.Addr { return correctnessTestAddr("127.0.0.1:9999") }

// RemoteAddr 返回固定地址。
func (c *correctnessTestConn) RemoteAddr() net.Addr { return correctnessTestAddr("127.0.0.1:50000") }

// SetDeadline 等是空实现（测试不依赖超时）。
func (c *correctnessTestConn) SetDeadline(_ time.Time) error      { return nil }
func (c *correctnessTestConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *correctnessTestConn) SetWriteDeadline(_ time.Time) error { return nil }

// correctnessTestAddr 是 net.Addr 的最小实现。
type correctnessTestAddr string

// Network 返回 tcp。
func (a correctnessTestAddr) Network() string { return "tcp" }

// String 返回地址文本。
func (a correctnessTestAddr) String() string { return string(a) }

// correctnessTestWriter 是支持 Flush/Hijack 的假 ResponseWriter。
type correctnessTestWriter struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	flushes  int
	conn     *correctnessTestConn
	hijacked bool
}

// newCorrectnessTestWriter 构造假 writer。
func newCorrectnessTestWriter() *correctnessTestWriter {
	return &correctnessTestWriter{header: http.Header{}}
}

// Header 返回 header map。
func (w *correctnessTestWriter) Header() http.Header { return w.header }

// Write 写正文。
func (w *correctnessTestWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(data)
}

// WriteHeader 记录状态码。
func (w *correctnessTestWriter) WriteHeader(status int) { w.status = status }

// Flush 记录一次 flush。
func (w *correctnessTestWriter) Flush() { w.flushes++ }

// Hijack 返回内存连接。
func (w *correctnessTestWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	w.conn = &correctnessTestConn{}
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}
