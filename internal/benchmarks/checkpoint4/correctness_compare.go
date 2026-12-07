package checkpoint4

// 本文件是采集正确性 harness 的比较器：把 w2x 输出、fixture 账本与账本期望逐字段对账。
//
// 设计原则：
//   - 比较器只接受账本声明的期望（CorrectnessBodyExpectation/CorrectnessStateExpectation）；
//   - 契约写明的合法差异（HEAD 无正文、gzip 解压后记录、超限整段丢弃……）显式记录成
//     ExpectedDifference 并引用契约章节，不用“放宽比较”绕过；
//   - 契约未收敛的形态（空正文的线上形状）单独标 uncertain，实际分支进报告，等宿主机确认；
//   - 所有不一致都产出结构化 diff（ID、字段、期望、实际），由硬门槛统一判失败。

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// CorrectnessDiff 是一条对账差异。
type CorrectnessDiff struct {
	// Scenario 是场景 ID。
	Scenario string `json:"scenario"`
	// CaseID 是账本记录 ID。
	CaseID string `json:"caseId,omitempty"`
	// Label 是批次或 wait 标签。
	Label string `json:"label,omitempty"`
	// TrafficID 是 w2x 返回的 opaque ID（能取到时）。
	TrafficID string `json:"trafficId,omitempty"`
	// Field 是差异字段路径。
	Field string `json:"field"`
	// Expected 与 Actual 是字段的期望值与实际值。
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	// Contract 是判定依据的契约章节。
	Contract string `json:"contract,omitempty"`
	// At 是这条差异被观察到的时刻（canonical UTC 毫秒）。
	At string `json:"at,omitempty"`
	// LoadAverage 是观察时的 1/5/15 分钟负载；取不到为 null。
	LoadAverage *[3]float64 `json:"loadAverage,omitempty"`
}

// CorrectnessExpectedDifference 是一条被接受的合法差异（或未收敛分支的观察）。
type CorrectnessExpectedDifference struct {
	// ID 是稳定差异标识。
	ID string `json:"id"`
	// Shape 是语料形状。
	Shape string `json:"shape"`
	// Field 是字段路径。
	Field string `json:"field"`
	// Expectation 是账本声明的期望。
	Expectation string `json:"expectation"`
	// Observed 是实际观察到的分支（uncertain 差异需要它来判断产品行为）。
	Observed string `json:"observed,omitempty"`
	// State 与 Completeness 是该分支对应记录的 state / 完整性文本。
	//
	// 零长正文的两种分支不仅 body.state 不同，记录是否被判成 incomplete 也不同；报告必须把这两件事
	// 一起写出来，协调者才能判断“合法的空正文被标成 incomplete”是不是预期行为。
	State        string `json:"state,omitempty"`
	Completeness string `json:"completeness,omitempty"`
	// Contract 是依据章节。
	Contract string `json:"contract"`
	// Uncertain 表示该分支尚未被契约收敛，需要宿主机确认。
	Uncertain bool `json:"uncertain"`
}

// CorrectnessCheck 是一组对账结果。
type CorrectnessCheck struct {
	// Kind 是 detail/search/wait/cleanup/replay/transport。
	Kind string `json:"kind"`
	// Label 是批次或 wait 标签。
	Label string `json:"label,omitempty"`
	// Expected 与 Compared 是期望/实际比较的条数。
	Expected int `json:"expected"`
	Compared int `json:"compared"`
	// Diffs 是不一致清单；任何一条都让硬门槛失败。
	Diffs []CorrectnessDiff `json:"diffs"`
	// ExpectedDifferences 是被接受且引用了契约的差异。
	ExpectedDifferences []CorrectnessExpectedDifference `json:"expectedDifferences"`
	// Notes 是对账口径说明。
	Notes []string `json:"notes"`
	// ObservedAt 是这组对账开始的时刻。
	ObservedAt string `json:"observedAt,omitempty"`
	// LoadAverage 是这组对账开始时的负载。
	LoadAverage *[3]float64 `json:"loadAverage,omitempty"`
}

// addDiff 追加一条差异。
func (c *CorrectnessCheck) addDiff(diff CorrectnessDiff) {
	c.Diffs = append(c.Diffs, diff)
}

// addExpectedDifference 追加一条被接受的合法差异。
func (c *CorrectnessCheck) addExpectedDifference(difference CorrectnessExpectedDifference) {
	for _, existing := range c.ExpectedDifferences {
		if existing.ID == difference.ID && existing.Shape == difference.Shape &&
			existing.Observed == difference.Observed {
			return
		}
	}
	c.ExpectedDifferences = append(c.ExpectedDifferences, difference)
}

// ---------------------------------------------------------------------------
// CLI 输出解码
// ---------------------------------------------------------------------------

// correctnessHeaderEntryView 是投影里的一条 header。
type correctnessHeaderEntryView struct {
	Name         string `json:"name"`
	OriginalName string `json:"originalName"`
	Value        string `json:"value"`
}

// correctnessHeaderBlockView 是一侧 header/trailer 块。
type correctnessHeaderBlockView struct {
	State     string                       `json:"state"`
	Entries   []correctnessHeaderEntryView `json:"entries"`
	Truncated bool                         `json:"truncated"`
}

// correctnessHeadersView 同时包含 headers 与 trailers。
type correctnessHeadersView struct {
	Headers  correctnessHeaderBlockView `json:"headers"`
	Trailers correctnessHeaderBlockView `json:"trailers"`
}

// correctnessBodyView 是正文投影。
type correctnessBodyView struct {
	State       string  `json:"state"`
	Encoding    *string `json:"encoding"`
	Data        *string `json:"data"`
	ContentType *string `json:"contentType"`
	StoredBytes int     `json:"storedBytes"`
	TotalBytes  *int    `json:"totalBytes"`
}

// decoded 解码 UTF-8 或 base64 正文。
func (b correctnessBodyView) decoded() ([]byte, error) {
	if b.Encoding == nil || b.Data == nil {
		return nil, fmt.Errorf("body state %q has no encoding/data", b.State)
	}
	return correctnessBodyDecoded(*b.Encoding, *b.Data)
}

// correctnessMessageView 是一侧已选投影。
type correctnessMessageView struct {
	Headers *correctnessHeadersView `json:"headers"`
	Body    *correctnessBodyView    `json:"body"`
}

// correctnessSummaryView 是 summary 投影。
type correctnessSummaryView struct {
	Method *string `json:"method"`
	URL    *string `json:"url"`
	Status *int    `json:"status"`
	// StartedAt 与 EndedAt 是 summary 的生命周期事实。
	//
	// 清理场景用它们判断残留记录是不是“没有 endTime 所以不会被按时间老化”的那一类：
	// lib/util/data-server.js:184-187 只在 curData.endTime 存在时才按 endTime 淘汰。
	StartedAt string  `json:"startedAt"`
	EndedAt   *string `json:"endedAt"`
}

// correctnessDetailView 是 `traffic detail` 的 data 子集。
type correctnessDetailView struct {
	TrafficID    string `json:"trafficId"`
	State        string `json:"state"`
	Completeness struct {
		Complete bool     `json:"complete"`
		Reasons  []string `json:"reasons"`
	} `json:"completeness"`
	MetadataIssues []json.RawMessage `json:"metadataIssues"`
	Selected       struct {
		Summary  *correctnessSummaryView `json:"summary"`
		Request  *correctnessMessageView `json:"request"`
		Response *correctnessMessageView `json:"response"`
	} `json:"selected"`
}

// correctnessSearchItemView 是 search/wait traffic item 的 data 子集。
type correctnessSearchItemView struct {
	ItemType     string `json:"itemType"`
	TrafficID    string `json:"trafficId"`
	State        string `json:"state"`
	Completeness struct {
		Complete bool     `json:"complete"`
		Reasons  []string `json:"reasons"`
	} `json:"completeness"`
	Summary *correctnessSummaryView `json:"-"`
}

// correctnessSearchSummaryView 是 search summary item。
type correctnessSearchSummaryView struct {
	ScannedCount  int  `json:"scannedCount"`
	MatchedCount  int  `json:"matchedCount"`
	ReturnedCount int  `json:"returnedCount"`
	Truncated     bool `json:"truncated"`
	Pushdown      struct {
		Applied bool    `json:"applied"`
		Field   *string `json:"field"`
		URL     *string `json:"url"`
		Reason  *string `json:"reason"`
	} `json:"pushdown"`
	ReadBytes int64 `json:"readBytes"`
	Source    struct {
		Kind        string `json:"kind"`
		SessionID   string `json:"sessionId"`
		SourceEpoch string `json:"sourceEpoch"`
		Coverage    struct {
			Scope       string   `json:"scope"`
			Continuity  string   `json:"continuity"`
			ReasonCodes []string `json:"reasonCodes"`
		} `json:"coverage"`
	} `json:"source"`
	Completeness struct {
		Complete bool     `json:"complete"`
		Reasons  []string `json:"reasons"`
	} `json:"completeness"`
}

// correctnessSearchView 是一次 search 的解析结果。
type correctnessSearchView struct {
	Items   []correctnessSearchItemView
	Summary correctnessSearchSummaryView
}

// decodeCorrectnessSearchData 解码 search 的 JSON 聚合输出。
//
// 成功时 data 是 traffic item + 一条 summary item 的数组；形状不对是 harness 解码错误，不是对账
// 差异——不能把“输出读不懂”当成“没有不一致”。
func decodeCorrectnessSearchData(data json.RawMessage) (correctnessSearchView, error) {
	var view correctnessSearchView
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return view, fmt.Errorf("correctness: decode search data: %w", err)
	}
	for index, entry := range raw {
		var probe struct {
			ItemType string `json:"itemType"`
		}
		if err := json.Unmarshal(entry, &probe); err != nil {
			return view, fmt.Errorf("correctness: decode search item %d: %w", index, err)
		}
		switch probe.ItemType {
		case "traffic":
			var wrapper struct {
				Traffic struct {
					TrafficID    string `json:"trafficId"`
					State        string `json:"state"`
					Completeness struct {
						Complete bool     `json:"complete"`
						Reasons  []string `json:"reasons"`
					} `json:"completeness"`
					Selected struct {
						Summary *correctnessSummaryView `json:"summary"`
					} `json:"selected"`
				} `json:"traffic"`
			}
			if err := json.Unmarshal(entry, &wrapper); err != nil {
				return view, fmt.Errorf("correctness: decode traffic item %d: %w", index, err)
			}
			view.Items = append(view.Items, correctnessSearchItemView{
				ItemType:     "traffic",
				TrafficID:    wrapper.Traffic.TrafficID,
				State:        wrapper.Traffic.State,
				Completeness: wrapper.Traffic.Completeness,
				Summary:      wrapper.Traffic.Selected.Summary,
			})
		case "summary":
			if index != len(raw)-1 {
				return view, fmt.Errorf("correctness: search summary item is not last (index %d of %d)", index, len(raw))
			}
			var wrapper struct {
				Summary correctnessSearchSummaryView `json:"summary"`
			}
			if err := json.Unmarshal(entry, &wrapper); err != nil {
				return view, fmt.Errorf("correctness: decode summary item: %w", err)
			}
			view.Summary = wrapper.Summary
		default:
			return view, fmt.Errorf("correctness: unexpected search item type %q", probe.ItemType)
		}
	}
	if len(raw) == 0 {
		return view, fmt.Errorf("correctness: search returned no items (summary is always present)")
	}
	return view, nil
}

// decodeCorrectnessDetailData 解码 detail 的 unary data。
func decodeCorrectnessDetailData(data json.RawMessage) (correctnessDetailView, error) {
	var view correctnessDetailView
	if err := json.Unmarshal(data, &view); err != nil {
		return view, fmt.Errorf("correctness: decode detail data: %w", err)
	}
	return view, nil
}

// ---------------------------------------------------------------------------
// 通用比较工具
// ---------------------------------------------------------------------------

// correctnessJoinValues 把值列表渲染成稳定文本（用于 diff）。
func correctnessJoinValues(values []string) string {
	if len(values) == 0 {
		return "<none>"
	}
	return strings.Join(values, ", ")
}

// correctnessFindHeaderValues 按小写名字取出条目的值（保持观察顺序）。
func correctnessFindHeaderValues(block correctnessHeaderBlockView, name string) []string {
	values := make([]string, 0)
	for _, entry := range block.Entries {
		if strings.EqualFold(entry.Name, name) {
			values = append(values, entry.Value)
		}
	}
	return values
}

// correctnessGroupExpectedHeaders 按小写名字归并期望值，保留首次出现顺序。
func correctnessGroupExpectedHeaders(headers []CorrectnessHeader) ([]string, map[string][]string) {
	order := make([]string, 0, len(headers))
	grouped := make(map[string][]string, len(headers))
	for _, header := range headers {
		key := strings.ToLower(header.Name)
		if _, exists := grouped[key]; !exists {
			order = append(order, key)
		}
		grouped[key] = append(grouped[key], header.Value)
	}
	return order, grouped
}

// correctnessHeaderValuesMatch 判断一组实际值是否等于期望值。
//
// Node 的 HTTP 解析会把同名 header 连接成单值（`x-dup: a` + `x-dup: b` → `"a, b"`），
// composer 契约 §3 的 `duplicate_request_headers_survive_replay` 探针记录的正是这个形状；因此
// 既接受“多条 entry 分别成条”，也接受“单条 entry 用 `, ` 连接”。两种形状都保留全部值，
// 不会掩盖丢失或改写。
func correctnessHeaderValuesMatch(expected, actual []string) (bool, bool) {
	if len(actual) == len(expected) {
		equal := true
		for index := range expected {
			if actual[index] != expected[index] {
				equal = false
				break
			}
		}
		if equal {
			return true, false
		}
	}
	if len(actual) == 1 && len(expected) > 1 {
		if actual[0] == strings.Join(expected, ", ") {
			return true, true
		}
	}
	return false, false
}

// compareHeaderBlock 逐项核对账本 header。
//
// 只比较账本里出现的名字：Whistle/Node 会自己加 Host、Accept-Encoding、Connection 等头，它们不属于
// 本次请求的设置面。账本里出现的头缺失或值不同都是差异。
func compareHeaderBlock(scenario string, c CorrectnessCase, side, contract string,
	expected []CorrectnessHeader, actual correctnessHeaderBlockView, out *CorrectnessCheck,
) {
	fieldPrefix := side + ".headers"
	if actual.State != "available" {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: fieldPrefix + ".state",
			Expected: "available", Actual: actual.State, Contract: contract,
		})
		return
	}
	if actual.Truncated {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: fieldPrefix + ".truncated",
			Expected: "false", Actual: "true", Contract: contract,
		})
	}
	order, grouped := correctnessGroupExpectedHeaders(expected)
	for _, name := range order {
		values := correctnessFindHeaderValues(actual, name)
		if len(values) == 0 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: fieldPrefix + "." + name,
				Expected: correctnessJoinValues(grouped[name]), Actual: "<missing>", Contract: contract,
			})
			continue
		}
		if matched, joined := correctnessHeaderValuesMatch(grouped[name], values); !matched {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: fieldPrefix + "." + name,
				Expected: correctnessJoinValues(grouped[name]), Actual: correctnessJoinValues(values),
				Contract: contract,
			})
			continue
		} else if joined {
			out.addExpectedDifference(CorrectnessExpectedDifference{
				ID: "duplicate-header-node-join", Shape: c.Shape, Field: fieldPrefix + "." + name,
				Expectation: correctnessJoinValues(grouped[name]),
				Observed:    correctnessJoinValues(values),
				Contract:    contractCompose + " §3（Node 把重复 header 连接成单值）",
			})
		}
		if !correctnessOriginalNameExpected(expected, name, actual) {
			out.addExpectedDifference(CorrectnessExpectedDifference{
				ID: "header-raw-name-fallback", Shape: c.Shape, Field: fieldPrefix + "." + name,
				Expectation: "originalName 保留发送时的大小写",
				Observed:    "originalName 回退为观察拼写（小写）",
				Contract:    contractGetData + " §14.3（rawHeaderNames 缺失时回退观察拼写）",
			})
		}
	}
}

// correctnessOriginalNameExpected 判断原始拼写是否与账本一致。
//
// 重复/大小写变体的同名 header 在 rawHeaderNames 里只有一个键，无法同时保留两种拼写；这种情况
// 不判差异。单个 header 时要求 originalName 非空且忽略大小写相等，混合大小写是否被保留作为事实
// 记录（契约 §14.3 允许回退到观察拼写）。
func correctnessOriginalNameExpected(expected []CorrectnessHeader, lowerName string,
	block correctnessHeaderBlockView,
) bool {
	expectedSpellings := make(map[string]struct{})
	for _, header := range expected {
		if strings.EqualFold(header.Name, lowerName) {
			expectedSpellings[header.Name] = struct{}{}
		}
	}
	if len(expectedSpellings) != 1 {
		return true
	}
	wantSpelling := ""
	for spelling := range expectedSpellings {
		wantSpelling = spelling
	}
	for _, entry := range block.Entries {
		if !strings.EqualFold(entry.Name, lowerName) {
			continue
		}
		if entry.OriginalName == "" {
			return false
		}
		if !strings.EqualFold(entry.OriginalName, wantSpelling) {
			return false
		}
		if entry.OriginalName != wantSpelling {
			return false
		}
	}
	return true
}

// compareTrailerBlock 核对一侧 trailers。
//
// 语料不发送 trailer：按 traffic-model.md §3.5，headers/trailers 缺失时 `Present=false`，投影是
// `state:"unavailable"` + 空 entries；trailers 缺失不算完整性缺口，所以这里不要求任何 reason。
// 把它期望成 “available 且空” 会把合法的缺失误判成差异（宿主机实测全部是 unavailable）。
func compareTrailerBlock(scenario string, c CorrectnessCase, side string,
	actual correctnessHeaderBlockView, out *CorrectnessCheck,
) {
	field := side + ".trailers.state"
	if actual.State != "unavailable" {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: field,
			Expected: "unavailable（没有发送 trailer）", Actual: actual.State,
			Contract: contractModel + " §3.5",
		})
	}
	if len(actual.Entries) != 0 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: side + ".trailers.entries",
			Expected: "空", Actual: fmt.Sprintf("%d 条", len(actual.Entries)),
			Contract: contractModel + " §3.5",
		})
	}
	if actual.Truncated {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: side + ".trailers.truncated",
			Expected: "false", Actual: "true", Contract: contractModel + " §3.5",
		})
	}
}

// contractForHeaders 返回 header 比较的依据。
//
// 请求头来自 Whistle 的 req.headers（Node 解析后的对象；契约 §7/§9），响应头来自 res.headers；
// 一侧条目的名字、顺序与原始拼写由 traffic-model §3.5 定义。
func contractForHeaders() string {
	return contractModel + " §3.5 / " + contractGetData + " §7"
}

// compareBodyAlternative 判断一个正文分支是否匹配。
func correctnessBodyStateMatches(alternative CorrectnessBodyAlternative, actual correctnessBodyView) bool {
	if alternative.State != actual.State {
		return false
	}
	switch alternative.State {
	case "available", "empty":
		bytes, err := actual.decoded()
		if err != nil {
			return false
		}
		return string(bytes) == string(alternative.Bytes)
	default:
		return true
	}
}

// compareBody 核对一侧正文，返回匹配到的分支。
func compareBody(scenario string, c CorrectnessCase, side string,
	expectation CorrectnessBodyExpectation, actual *correctnessBodyView,
	recordState string, recordReasons []string, out *CorrectnessCheck,
) CorrectnessBodyAlternative {
	fallback := CorrectnessBodyAlternative{State: "available", ExpectedState: "complete"}
	if len(expectation.Alternatives) > 0 {
		fallback = expectation.Alternatives[0]
	}
	if actual == nil {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: side + ".body",
			Expected: "正文投影存在", Actual: "<missing>", Contract: expectation.Contract,
		})
		return fallback
	}
	for _, alternative := range expectation.Alternatives {
		if alternative.State != actual.State {
			continue
		}
		switch alternative.State {
		case "available", "empty":
			bytes, err := actual.decoded()
			if err != nil {
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, CaseID: c.ID, Field: side + ".body.encoding",
					Expected: "utf8 或 base64 且 data 可解码", Actual: err.Error(), Contract: expectation.Contract,
				})
				return alternative
			}
			expectedEncoding := "base64"
			if isUTF8Bytes(alternative.Bytes) {
				expectedEncoding = "utf8"
			}
			if actual.Encoding == nil || *actual.Encoding != expectedEncoding {
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, CaseID: c.ID, Field: side + ".body.encoding",
					Expected: expectedEncoding, Actual: correctnessOptionalString(actual.Encoding),
					Contract: contractModel + " §5.2（正文编码只由已存字节的 UTF-8 校验决定）",
				})
			}
			if string(bytes) != string(alternative.Bytes) {
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, CaseID: c.ID, Field: side + ".body.sha256",
					Expected: sha256Hex(alternative.Bytes), Actual: sha256Hex(bytes), Contract: expectation.Contract,
				})
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, CaseID: c.ID, Field: side + ".body.storedBytes",
					Expected: fmt.Sprint(len(alternative.Bytes)), Actual: fmt.Sprint(actual.StoredBytes),
					Contract: expectation.Contract,
				})
			}
			if actual.TotalBytes == nil || *actual.TotalBytes != len(alternative.Bytes) {
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, CaseID: c.ID, Field: side + ".body.totalBytes",
					Expected: fmt.Sprint(len(alternative.Bytes)), Actual: correctnessOptionalInt(actual.TotalBytes),
					Contract: expectation.Contract,
				})
			}
			if actual.StoredBytes != len(alternative.Bytes) {
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, CaseID: c.ID, Field: side + ".body.storedBytes",
					Expected: fmt.Sprint(len(alternative.Bytes)), Actual: fmt.Sprint(actual.StoredBytes),
					Contract: expectation.Contract,
				})
			}
		}
		if expectation.Uncertain {
			out.addExpectedDifference(CorrectnessExpectedDifference{
				ID: "uncertain-body-shape", Shape: c.Shape, Field: side + ".body.state",
				Expectation:  correctnessAlternativesText(expectation.Alternatives),
				Observed:     alternative.State,
				State:        recordState,
				Completeness: correctnessCompletenessText(recordState, recordReasons),
				Contract:     expectation.Contract,
				Uncertain:    true,
			})
		}
		return alternative
	}
	out.addDiff(CorrectnessDiff{
		Scenario: scenario, CaseID: c.ID, Field: side + ".body.state",
		Expected: correctnessAlternativesText(expectation.Alternatives),
		Actual:   actual.State, Contract: expectation.Contract,
	})
	return fallback
}

// isUTF8Bytes 用与投影相同的判据：整体一次 UTF-8 校验。
func isUTF8Bytes(body []byte) bool {
	return utf8.Valid(body)
}

// correctnessAlternativesText 渲染期望分支列表。
func correctnessAlternativesText(alternatives []CorrectnessBodyAlternative) string {
	parts := make([]string, 0, len(alternatives))
	for _, alternative := range alternatives {
		if alternative.State == "available" || alternative.State == "empty" {
			parts = append(parts, fmt.Sprintf("%s(%d bytes,sha=%s)", alternative.State,
				len(alternative.Bytes), sha256Hex(alternative.Bytes)[:12]))
			continue
		}
		parts = append(parts, alternative.State)
	}
	return strings.Join(parts, " | ")
}

// correctnessOptionalString 渲染可空字符串。
func correctnessOptionalString(value *string) string {
	if value == nil {
		return "null"
	}
	return *value
}

// correctnessOptionalInt 渲染可空整数。
func correctnessOptionalInt(value *int) string {
	if value == nil {
		return "null"
	}
	return fmt.Sprint(*value)
}

// correctnessCompletenessText 渲染记录的 state 与完整性，供不确定分支的报告使用。
func correctnessCompletenessText(state string, reasons []string) string {
	complete := state == "complete" && len(reasons) == 0
	return fmt.Sprintf("complete=%t reasons=[%s]", complete, strings.Join(reasons, ","))
}

// correctnessStringValue 渲染可空字符串（无 null 标记时用）。
func correctnessStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// correctnessIntValue 渲染可空整数（无 null 标记时用）。
func correctnessIntValue(value *int) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(*value)
}

// compareStateAndCompleteness 按匹配到的正文分支核对 state 与完整性。
//
// 完整性 reason 是闭集合：RequiredReasons 必须全部出现，任何未在 AllowedReasons 里的 reason 都是
// 差异；complete 必须与 “state==complete 且 reasons 为空”一致（traffic-model §3.1/§4）。
func compareStateAndCompleteness(scenario string, c CorrectnessCase, actualState string, complete bool,
	reasons []string, expectedState string, required []string, allowed []string, contract string,
	out *CorrectnessCheck,
) {
	if actualState != expectedState {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "state",
			Expected: expectedState, Actual: actualState, Contract: contract,
		})
	}
	for _, reason := range required {
		if !containsString(reasons, reason) {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: "completeness.reasons",
				Expected: "包含 " + reason, Actual: correctnessJoinValues(reasons), Contract: contract,
			})
		}
	}
	for _, reason := range reasons {
		if !containsString(allowed, reason) {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: "completeness.reasons",
				Expected: "仅允许 " + correctnessJoinValues(allowed), Actual: reason, Contract: contract,
			})
		}
	}
	expectedComplete := expectedState == "complete" && len(reasons) == 0
	if complete != expectedComplete {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "completeness.complete",
			Expected: fmt.Sprint(expectedComplete), Actual: fmt.Sprint(complete),
			Contract: contractModel + " §3.1（不能用 len(reasons)==0 反推 complete）",
		})
	}
}

// containsString 判断切片是否包含值。
func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

// CompareDetailCase 核对一条记录的完整投影。
func CompareDetailCase(scenario string, c CorrectnessCase, view correctnessDetailView, out *CorrectnessCheck) {
	out.Compared++
	if view.TrafficID == "" {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "trafficId",
			Expected: "非空 opaque ID", Actual: "<empty>", Contract: contractCommand + " §4",
		})
	}
	if view.Selected.Summary == nil {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "selected.summary",
			Expected: "存在（--select 包含 summary）", Actual: "<missing>", Contract: contractCommand + " §4",
		})
	} else {
		if correctnessStringValue(view.Selected.Summary.Method) != c.Method {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: "summary.method",
				Expected: c.Method, Actual: correctnessStringValue(view.Selected.Summary.Method),
				Contract: contractGetData + " §7",
			})
		}
		if correctnessStringValue(view.Selected.Summary.URL) != c.Absolute {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: "summary.url",
				Expected: c.Absolute, Actual: correctnessStringValue(view.Selected.Summary.URL),
				Contract: contractGetData + " §7（记录 URL 原文）",
			})
		}
		if correctnessIntValue(view.Selected.Summary.Status) != fmt.Sprint(c.ExpectStatus) {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: "summary.status",
				Expected: fmt.Sprint(c.ExpectStatus), Actual: correctnessIntValue(view.Selected.Summary.Status),
				Contract: contractGetData + " §8（中断记录仍是真实状态码）",
			})
		}
	}
	if view.Selected.Request == nil || view.Selected.Request.Headers == nil {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "selected.request.headers",
			Expected: "存在（--select 包含 req.headers）", Actual: "<missing>", Contract: contractCommand + " §4",
		})
	} else {
		compareHeaderBlock(scenario, c, "request", contractForHeaders(), c.RequestHeaders,
			view.Selected.Request.Headers.Headers, out)
		compareTrailerBlock(scenario, c, "request", view.Selected.Request.Headers.Trailers, out)
	}
	if view.Selected.Response == nil || view.Selected.Response.Headers == nil {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "selected.response.headers",
			Expected: "存在（--select 包含 res.headers）", Actual: "<missing>", Contract: contractCommand + " §4",
		})
	} else {
		compareHeaderBlock(scenario, c, "response", contractForHeaders(), c.Response.Headers,
			view.Selected.Response.Headers.Headers, out)
		compareTrailerBlock(scenario, c, "response", view.Selected.Response.Headers.Trailers, out)
	}
	requestBranch := CorrectnessBodyAlternative{State: "absent", ExpectedState: "complete"}
	if view.Selected.Request != nil && view.Selected.Request.Body != nil {
		requestBranch = compareBody(scenario, c, "request", c.ExpectRequest, view.Selected.Request.Body,
			view.State, view.Completeness.Reasons, out)
	} else {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "request.body",
			Expected: "存在（--select 包含 req.body）", Actual: "<missing>", Contract: contractCommand + " §4",
		})
	}
	responseBranch := CorrectnessBodyAlternative{State: "absent", ExpectedState: "complete"}
	if view.Selected.Response != nil && view.Selected.Response.Body != nil {
		responseBranch = compareBody(scenario, c, "response", c.ExpectResponse, view.Selected.Response.Body,
			view.State, view.Completeness.Reasons, out)
	} else {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "response.body",
			Expected: "存在（--select 包含 res.body）", Actual: "<missing>", Contract: contractCommand + " §4",
		})
	}
	expectedState := combineBodyStates(requestBranch.ExpectedState, responseBranch.ExpectedState)
	required := append([]string(nil), c.ExpectState.RequiredReasons...)
	allowed := append([]string(nil), c.ExpectState.AllowedReasons...)
	for _, branch := range []CorrectnessBodyAlternative{requestBranch, responseBranch} {
		if branch.Reason != "" {
			required = appendUnique(required, branch.Reason)
			allowed = appendUnique(allowed, branch.Reason)
		}
	}
	compareStateAndCompleteness(scenario, c, view.State, view.Completeness.Complete,
		view.Completeness.Reasons, expectedState, required, allowed, c.ExpectState.Contract, out)
	if len(view.MetadataIssues) > 0 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "metadataIssues",
			Expected: "无（语料所有字段都是合法值）", Actual: fmt.Sprintf("%d 条", len(view.MetadataIssues)),
			Contract: contractModel + " §3.9",
		})
	}
}

// combineBodyStates 把两侧正文分支折算成记录 state 的期望。
func combineBodyStates(request, response string) string {
	if request == "aborted" || response == "aborted" {
		return "aborted"
	}
	if request == "incomplete" || response == "incomplete" {
		return "incomplete"
	}
	return "complete"
}

// IDURL 返回账本的绝对 URL。
//
// `Absolute` 由运行层在发送前写入（fixture 的监听地址在运行期才知道）；纯函数与离线单测里没有
// origin 时退回路径 + query，仍然能比较 URL 的其余部分。
func (c CorrectnessCase) IDURL() string {
	if c.Absolute != "" {
		return c.Absolute
	}
	return c.Path + "?" + c.Query
}

// CompareSearchBatch 核对一次批量 search 的完整性与 summary。
func CompareSearchBatch(scenario, label string, expected []CorrectnessCase, view correctnessSearchView,
	limit int, sessionID string, out *CorrectnessCheck,
) {
	out.Expected += len(expected)
	byURL := make(map[string]CorrectnessCase, len(expected))
	for _, item := range expected {
		byURL[item.IDURL()] = item
	}
	seenIDs := make(map[string]struct{}, len(view.Items))
	seenURLs := make(map[string]int, len(view.Items))
	for _, item := range view.Items {
		out.Compared++
		if item.TrafficID == "" {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: label, Field: "trafficId",
				Expected: "非空 opaque ID", Actual: "<empty>", Contract: contractCommand + " §3",
			})
			continue
		}
		if _, duplicate := seenIDs[item.TrafficID]; duplicate {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "trafficId",
				Expected: "同一批内唯一", Actual: "重复出现", Contract: contractCommand + " §3.4",
			})
		}
		seenIDs[item.TrafficID] = struct{}{}
		url := ""
		if item.Summary != nil {
			url = correctnessStringValue(item.Summary.URL)
		}
		seenURLs[url]++
		if _, known := byURL[url]; !known {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "summary.url",
				Expected: "本批次账本里的 URL", Actual: url, Contract: contractFilter + " §1（子串匹配）",
			})
		}
		expectedCase := byURL[url]
		compareItemState(scenario, expectedCase, item, out)
	}
	for url, count := range seenURLs {
		if count > 1 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: label, Field: "summary.url",
				Expected: "每个 URL 恰好一条", Actual: fmt.Sprintf("%s × %d", url, count),
				Contract: contractCommand + " §3.4（不漏不重）",
			})
		}
	}
	for url := range byURL {
		if seenURLs[url] == 0 && len(expected) <= limit {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: label, Field: "summary.url",
				Expected: "命中且返回 " + url, Actual: "<missing>", Contract: contractCommand + " §3.4",
			})
		}
	}
	compareSearchSummary(scenario, label, len(expected), len(view.Items), limit, view.Summary, sessionID, out)
}

// compareItemState 核对 search 单条的 state/completeness（不确定分支按实际原因判定）。
func compareItemState(scenario string, expected CorrectnessCase, item correctnessSearchItemView,
	out *CorrectnessCheck,
) {
	if expected.ID == "" {
		return
	}
	actualState := item.State
	reasons := item.Completeness.Reasons
	expectedState := expected.ExpectState.State
	if expected.ExpectRequest.Uncertain || expected.ExpectResponse.Uncertain {
		// summary 投影里没有正文状态；只要求 state 与 reason 自洽，并允许契约未收敛的两条分支。
		expectedState = actualState
		if actualState == "complete" && len(reasons) != 0 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: expected.ID, Field: "state",
				Expected: "complete 且无 reason", Actual: correctnessJoinValues(reasons),
				Contract: contractModel + " §3.1",
			})
		}
		if actualState == "incomplete" && !containsString(reasons, "body-missing") {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: expected.ID, Field: "completeness.reasons",
				Expected: "包含 body-missing", Actual: correctnessJoinValues(reasons),
				Contract: contractModel + " §4",
			})
		}
	}
	required := expected.ExpectState.RequiredReasons
	allowed := expected.ExpectState.AllowedReasons
	compareStateAndCompleteness(scenario, expected, actualState, item.Completeness.Complete, reasons,
		expectedState, required, allowed, expected.ExpectState.Contract, out)
	if item.Summary != nil {
		if correctnessStringValue(item.Summary.Method) != expected.Method {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: expected.ID, Field: "summary.method",
				Expected: expected.Method, Actual: correctnessStringValue(item.Summary.Method),
				Contract: contractGetData + " §7",
			})
		}
		if correctnessIntValue(item.Summary.Status) != fmt.Sprint(expected.ExpectStatus) {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: expected.ID, Field: "summary.status",
				Expected: fmt.Sprint(expected.ExpectStatus), Actual: correctnessIntValue(item.Summary.Status),
				Contract: contractGetData + " §8",
			})
		}
	}
}

// CompareSearchSingle 核对按唯一 ID 的一次 search：必须恰好一条。
func CompareSearchSingle(scenario string, expected CorrectnessCase, view correctnessSearchView,
	sessionID string, out *CorrectnessCheck,
) {
	out.Expected++
	if len(view.Items) != 1 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: expected.ID, Field: "items",
			Expected: "恰好 1 条", Actual: fmt.Sprintf("%d 条", len(view.Items)),
			Contract: contractCommand + " §3.2（全量扫描、不漏不重）",
		})
	}
	if view.Summary.MatchedCount != 1 || view.Summary.ReturnedCount != 1 || view.Summary.Truncated {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: expected.ID, Field: "summary",
			Expected: "matchedCount=1 returnedCount=1 truncated=false",
			Actual: fmt.Sprintf("matchedCount=%d returnedCount=%d truncated=%t",
				view.Summary.MatchedCount, view.Summary.ReturnedCount, view.Summary.Truncated),
			Contract: contractCommand + " §3.4",
		})
	}
	if len(view.Items) == 1 {
		item := view.Items[0]
		out.Compared++
		url := ""
		if item.Summary != nil {
			url = correctnessStringValue(item.Summary.URL)
		}
		if url != expected.IDURL() {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: expected.ID, TrafficID: item.TrafficID, Field: "summary.url",
				Expected: expected.IDURL(), Actual: url, Contract: contractFilter + " §1",
			})
		}
		compareItemState(scenario, expected, item, out)
	}
	compareSearchSummary(scenario, expected.ID, 1, len(view.Items), 50, view.Summary, sessionID, out)
}

// compareSearchSummary 核对 summary 的计数、下推与 coverage。
func compareSearchSummary(scenario, label string, expectedMatched, returned, limit int,
	summary correctnessSearchSummaryView, sessionID string, out *CorrectnessCheck,
) {
	expectedReturned := expectedMatched
	if expectedReturned > limit {
		expectedReturned = limit
	}
	if summary.MatchedCount != expectedMatched {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.matchedCount",
			Expected: fmt.Sprint(expectedMatched), Actual: fmt.Sprint(summary.MatchedCount),
			Contract: contractCommand + " §3.4",
		})
	}
	if summary.ReturnedCount != returned {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.returnedCount",
			Expected: fmt.Sprint(returned), Actual: fmt.Sprint(summary.ReturnedCount),
			Contract: contractCommand + " §3.4（returnedCount 与调用方看到的条数恒等）",
		})
	}
	if summary.ReturnedCount != expectedReturned {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.returnedCount",
			Expected: fmt.Sprint(expectedReturned), Actual: fmt.Sprint(summary.ReturnedCount),
			Contract: contractCommand + " §3.4（--limit 只限制返回条数）",
		})
	}
	expectedTruncated := expectedMatched > expectedReturned
	if summary.Truncated != expectedTruncated {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.truncated",
			Expected: fmt.Sprint(expectedTruncated), Actual: fmt.Sprint(summary.Truncated),
			Contract: contractCommand + " §3.4",
		})
	}
	if summary.ScannedCount < summary.MatchedCount {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.scannedCount",
			Expected: ">= matchedCount", Actual: fmt.Sprint(summary.ScannedCount),
			Contract: contractCommand + " §3.4（scannedCount 是实际求值条数）",
		})
	}
	// 过滤式是裸 URL 子串，按 traffic-filter.md §5 必须能下推；下推不是结果正确性的前提，
	// 但“能下推却没下推”会让报告里的扫描量与设计不符，因此作为差异记录。
	if !summary.Pushdown.Applied {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.pushdown.applied",
			Expected: "true（过滤式是 URL 子串）", Actual: "false",
			Contract: contractFilter + " §5.2",
		})
	} else {
		if correctnessStringValue(summary.Pushdown.Field) != "url" {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: label, Field: "summary.pushdown.field",
				Expected: "url", Actual: correctnessStringValue(summary.Pushdown.Field),
				Contract: contractFilter + " §5.2",
			})
		}
		if strings.TrimSpace(correctnessStringValue(summary.Pushdown.URL)) == "" {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: label, Field: "summary.pushdown.url",
				Expected: "非空下推针", Actual: "<empty>", Contract: contractFilter + " §5.2",
			})
		}
		if summary.Pushdown.Reason != nil {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: label, Field: "summary.pushdown.reason",
				Expected: "null（已下推）", Actual: *summary.Pushdown.Reason, Contract: contractCommand + " §3.5",
			})
		}
	}
	if summary.Source.Kind != "whistle-cache" {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.source.kind",
			Expected: "whistle-cache", Actual: summary.Source.Kind, Contract: contractSource + " §5",
		})
	}
	if sessionID != "" && summary.Source.SessionID != sessionID {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.source.sessionId",
			Expected: sessionID, Actual: summary.Source.SessionID, Contract: contractSource + " §5",
		})
	}
	if summary.Source.SourceEpoch == "" {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.source.sourceEpoch",
			Expected: "非空 incarnation", Actual: "<empty>", Contract: contractSource + " §5",
		})
	}
	if summary.Source.Coverage.Scope != "retained-cache" {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.source.coverage.scope",
			Expected: "retained-cache", Actual: summary.Source.Coverage.Scope, Contract: contractSource + " §5",
		})
	}
	if !containsString(summary.Source.Coverage.ReasonCodes, "no-eviction-ledger") {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.source.coverage.reasonCodes",
			Expected: "包含 no-eviction-ledger", Actual: correctnessJoinValues(summary.Source.Coverage.ReasonCodes),
			Contract: contractSource + " §5",
		})
	}
	continuity := summary.Source.Coverage.Continuity
	switch continuity {
	case "unknown", "known-gap":
	default:
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.source.coverage.continuity",
			Expected: "unknown 或 known-gap", Actual: continuity, Contract: contractSource + " §5",
		})
	}
	expectedComplete := len(summary.Completeness.Reasons) == 0 && continuity != "known-gap"
	if summary.Completeness.Complete != expectedComplete {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.completeness.complete",
			Expected: fmt.Sprint(expectedComplete), Actual: fmt.Sprint(summary.Completeness.Complete),
			Contract: contractCommand + " §3.5（known-gap 时 complete:false）",
		})
	}
	if summary.ReadBytes <= 0 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: label, Field: "summary.readBytes",
			Expected: "> 0", Actual: fmt.Sprint(summary.ReadBytes), Contract: contractCommand + " §3.5",
		})
	}
}

// CorrectnessWaitRun 是一次 wait 的事实投影（由运行层从真实子进程收集）。
type CorrectnessWaitRun struct {
	// Label 是 wait 标签。
	Label string
	// Filter 是过滤式原文。
	Filter string
	// Count 是 --count。
	Count int
	// ExitCode 是退出码；nil 表示没有正常退出。
	ExitCode *int
	// Ready 表示收到 ready 帧。
	Ready bool
	// ErrorCode 是 failed end 的错误码。
	ErrorCode string
	// Matched 与 MatchedCount 来自 summary。
	Matched      bool
	MatchedCount int
	// Items 是交付的 traffic item（summary 投影）。
	Items []correctnessSearchItemView
}

// CompareWaitRun 核对一次 wait：恰好交付、不漏不误、内容属于账本。
func CompareWaitRun(scenario string, run CorrectnessWaitRun, expected []CorrectnessCase,
	forbidden map[string]bool, out *CorrectnessCheck,
) {
	out.Expected += len(expected)
	if !run.Ready {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: run.Label, Field: "ready",
			Expected: "收到 ready 帧", Actual: "<missing>", Contract: contractCommand + " §6.3",
		})
	}
	if run.ExitCode == nil || *run.ExitCode != 0 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: run.Label, Field: "exitCode",
			Expected: "0", Actual: correctnessOptionalInt(run.ExitCode),
			Contract: contractCommand + " §6.4",
		})
	}
	if run.ErrorCode != "" {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: run.Label, Field: "error.code",
			Expected: "<none>", Actual: run.ErrorCode, Contract: contractCommand + " §6.4",
		})
	}
	if !run.Matched || run.MatchedCount != len(expected) {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: run.Label, Field: "summary.matchedCount",
			Expected: fmt.Sprintf("matched=true matchedCount=%d", len(expected)),
			Actual:   fmt.Sprintf("matched=%t matchedCount=%d", run.Matched, run.MatchedCount),
			Contract: contractCommand + " §6.2",
		})
	}
	if run.Count != len(expected) {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Label: run.Label, Field: "count",
			Expected: fmt.Sprint(len(expected)), Actual: fmt.Sprint(run.Count),
			Contract: contractCommand + " §6.1",
		})
	}
	byURL := make(map[string]CorrectnessCase, len(expected))
	for _, item := range expected {
		byURL[item.IDURL()] = item
	}
	seen := make(map[string]int, len(run.Items))
	for _, item := range run.Items {
		out.Compared++
		url := ""
		if item.Summary != nil {
			url = correctnessStringValue(item.Summary.URL)
		}
		seen[url]++
		if forbidden[url] {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "summary.url",
				Expected: "ready 之前已存在于缓存的请求不得交付", Actual: url,
				Contract: contractCommand + " §6.3（起点固定为 ready 时的缓存尾）",
			})
			continue
		}
		itemCase, known := byURL[url]
		if !known {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "summary.url",
				Expected: "本 wait 的目标 URL", Actual: url, Contract: contractFilter + " §1",
			})
			continue
		}
		compareItemState(scenario, itemCase, item, out)
	}
	for url, count := range seen {
		if count > 1 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: run.Label, Field: "items",
				Expected: "同一目标只交付一次", Actual: fmt.Sprintf("%s × %d", url, count),
				Contract: contractCommand + " §6.2（distinct 目标数）",
			})
		}
	}
	for url := range byURL {
		if seen[url] == 0 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Label: run.Label, Field: "items",
				Expected: "交付 " + url, Actual: "<missing>", Contract: contractCommand + " §6.2",
			})
		}
	}
}

// Whistle 2.10.9 的缓存清理参数（lib/util/data-server.js:18-24）。
//
// 这些数值是被包装对象的外部事实，不是 harness 的策略：强制截断的 3N 门槛与 2N 保留量、
// 每 6s 一个 tick、按 endTime 老化的 2 分钟窗口，直接决定清理场景能断言什么。
const (
	// correctnessWhistleClearInterval 是 clearCache 的 tick 间隔（CLEAR_INTERVAL）。
	correctnessWhistleClearInterval = 6 * time.Second
	// correctnessWhistleCacheTime 是 endTime 超过多久后按时间老化（CACHE_TIME）。
	correctnessWhistleCacheTime = 2 * time.Minute
	// correctnessWhistleOverflowRatio 与 correctnessWhistleRetainRatio 是强制截断的倍数：
	// len >= 3N 时把最旧的前缀删到剩 2N（MAX_CACHE_SIZE）。
	correctnessWhistleOverflowRatio = 3
	correctnessWhistleRetainRatio   = 2
)

// correctnessCleanupSample 是一次整批 matchedCount 轻量观察。
type correctnessCleanupSample struct {
	// Elapsed 是相对发送结束的时刻。
	Elapsed time.Duration
	// MatchedCount 是本次运行当前保留的记录条数。
	MatchedCount int
}

// correctnessCleanupTimeline 把观察序列渲染成一行可复核的时间线。
func correctnessCleanupTimeline(samples []correctnessCleanupSample) string {
	if len(samples) == 0 {
		return "<no samples>"
	}
	parts := make([]string, 0, len(samples))
	for _, sample := range samples {
		parts = append(parts, fmt.Sprintf("%s=%d", sample.Elapsed.Round(100*time.Millisecond), sample.MatchedCount))
	}
	return strings.Join(parts, " ")
}

// correctnessCleanupSettled 判断观测序列是否已经证明「强制截断已发生且计数停止变化」。
//
// 依据 lib/util/data-server.js:168-202：
//   - len <= N 时 clearCache 直接返回，什么都不删；
//   - len >= 3N 的 tick 无条件删掉最旧的前缀、保留 2N 条，因此截断完成后整批计数不会超过
//     total-N（至少删掉 N 条）；
//   - 之后的 tick 只要 len > N 就按 endTime 删 2 分钟前的记录，所以截断后到最早记录满 2 分钟
//     之前计数保持不变，连续两次观察相同即落在同一个 tick 之间的稳定窗口。
//
// 计数仍在变说明跨了 tick（截断刚发生或时间老化已经开始），此时取桶计数会得到混合快照。
func correctnessCleanupSettled(samples []correctnessCleanupSample, total, cacheSize int) (bool, string) {
	if len(samples) < 2 {
		return false, "需要两次观察"
	}
	last := samples[len(samples)-1]
	previous := samples[len(samples)-2]
	ceiling := total - cacheSize
	if last.MatchedCount > ceiling || previous.MatchedCount > ceiling {
		return false, fmt.Sprintf("整批 matchedCount 仍大于 total-reqCacheSize=%d（强制截断未发生）", ceiling)
	}
	if last.MatchedCount != previous.MatchedCount {
		return false, "两次观察之间整批 matchedCount 变了"
	}
	return true, ""
}

// correctnessCleanupTruncationObserved 判断时间线里是否出现过强制截断的签名。
//
// 只在报告里当证据用：相邻两次观察之间一次少掉至少 reqCacheSize 条，符合“len>=3N 的 tick 删掉
// ≥N 条前缀”。按 endTime 老化也可能一次删掉很多条（所有记录都超过 2 分钟时），因此这个签名只能
// 说明“很可能发生了强制截断”，不能单独作为断言。
func correctnessCleanupTruncationObserved(samples []correctnessCleanupSample, cacheSize int) bool {
	for index := 1; index < len(samples); index++ {
		if samples[index-1].MatchedCount-samples[index].MatchedCount >= cacheSize {
			return true
		}
	}
	return false
}

// correctnessCleanupSnapshotConsistent 判断桶计数、桶条目数与整批 matchedCount 能否拼成同一快照。
//
// 每个桶 search 用 --limit=桶容量，所以桶内所有记录都必须被返回（条目数 = matchedCount）；桶计数
// 之和又必须等于整批 matchedCount。任一不成立就说明测量跨了清理 tick，得到的是混合计数——这种情况
// 必须重测，不能当成产品缺口。
func correctnessCleanupSnapshotConsistent(bucketCounts, bucketItemCounts []int, total, bucketSize,
	wholeMatched int,
) bool {
	if len(bucketCounts) == 0 || len(bucketCounts) != len(bucketItemCounts) {
		return false
	}
	sum := 0
	for bucket, count := range bucketCounts {
		capacity := bucketCapacity(total, bucketSize, bucket)
		if count < 0 || count > capacity {
			return false
		}
		if bucketItemCounts[bucket] != count {
			return false
		}
		sum += count
	}
	return sum == wholeMatched
}

// bucketCapacity 返回一个桶里可能存在的最大记录数（最后一批可能不足 bucketSize 条）。
func bucketCapacity(total, bucketSize, bucket int) int {
	capacity := bucketSize
	if remaining := total - bucket*bucketSize; remaining < capacity {
		capacity = remaining
	}
	if capacity < 0 {
		capacity = 0
	}
	return capacity
}

// correctnessCleanupIndexFromURL 把清理场景的一条记录 URL 映射回账本下标。
//
// URL 形状固定为 /w2xc/<run>/<batch>/<bucket>/<slot>/<shape>，下标是 bucket*bucketSize+slot。
// 返回的 reason 非空表示这条条目无法归因（URL 不可解析、不是账本形状、批次/坐标越界）：
// 桶计数与条目集合必须能一一对应，映射失败不能静默跳过，否则“不漏不重”无从判定。
func correctnessCleanupIndexFromURL(rawURL, batch string, bucketSize, total int) (int, string) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Path == "" {
		return 0, "url 不可解析: " + rawURL
	}
	id, ok := correctnessCaseIDFromPath(parsed.Path)
	if !ok {
		return 0, "url 路径不是账本形状: " + parsed.Path
	}
	parts := strings.Split(id, "/")
	if len(parts) != 4 {
		return 0, "账本 ID 分量数不是 4: " + id
	}
	if parts[1] != batch {
		return 0, fmt.Sprintf("批次 %q 不是 %q", parts[1], batch)
	}
	bucket, err := strconv.Atoi(parts[2])
	if err != nil || bucket < 0 {
		return 0, "桶号不是非负十进制: " + parts[2]
	}
	slot, err := strconv.Atoi(parts[3])
	if err != nil || slot < 0 || slot >= bucketSize {
		return 0, "槽号不在桶容量内: " + parts[3]
	}
	index := bucket*bucketSize + slot
	if index >= total {
		return 0, "下标超出账本范围"
	}
	return index, ""
}

// CorrectnessCleanupWindow 记录一次清理测量相对 Whistle 清理/老化窗口的位置。
//
// 存在的意义是让“测量在按时间老化开始之前完成”这件事可复核：报告里既有实际窗口时间，也能看出
// 断言用了哪套口径——老化前可以用 total-N / 2N 的保留量界与“最新桶完整”，老化开始后保留集会被
// endTime 逐批删掉，只剩上限与如实性检查。
type CorrectnessCleanupWindow struct {
	// SendStartedAt 与 SendFinishedAt 是账本发送的起止时刻。
	SendStartedAt  time.Time
	SendFinishedAt time.Time
	// SettledAt 是观测到“强制截断已发生且计数稳定”的时刻。
	SettledAt time.Time
	// MeasureStartedAt 与 MeasureFinishedAt 是桶枚举与整批 summary 的起止时刻。
	MeasureStartedAt  time.Time
	MeasureFinishedAt time.Time
	// TruncationObserved 表示时间线里出现过一次至少 reqCacheSize 条的整批下降。
	TruncationObserved bool
}

// AgingStartsAt 返回最早可能开始按 endTime 老化的时刻。
//
// 每条记录的 endTime 都不早于发送开始，所以 sendStartedAt+CACHE_TIME 之前不可能有记录被老化删除。
func (w CorrectnessCleanupWindow) AgingStartsAt() time.Time {
	if w.SendStartedAt.IsZero() {
		return time.Time{}
	}
	return w.SendStartedAt.Add(correctnessWhistleCacheTime)
}

// BeforeAging 表示这次测量是否完整落在按时间老化开始之前。
//
// 要求测量*结束*时刻早于老化起点：只要有一次读取可能看到老化后的缓存，就不能再用只有老化前才成立
// 的保留量下界与“最新桶完整”断言。
func (w CorrectnessCleanupWindow) BeforeAging() bool {
	if w.SendStartedAt.IsZero() || w.MeasureStartedAt.IsZero() || w.MeasureFinishedAt.IsZero() {
		return false
	}
	return w.MeasureFinishedAt.Before(w.AgingStartsAt())
}

// CorrectnessCleanupView 是清理与 coverage 场景的对账输入。
type CorrectnessCleanupView struct {
	// Total 是发送总数；BucketSize 是每个桶的账本容量。
	Total      int
	BucketSize int
	// CacheSize 是 Session 的 --req-cache-size（N）。
	CacheSize int
	// BucketCounts 是每个桶 search 的 matchedCount。
	BucketCounts []int
	// Present 是按账本下标（bucket*BucketSize+slot）的保留事实，长度必须等于 Total。
	//
	// 它由每个桶 search 返回的条目还原，和 BucketCounts（计数）是两个独立视图：二者一致才说明
	// 同一快照内没有漏报或重复。
	Present []bool
	// Limit 是整批 search 用的 --limit。
	Limit int
	// Summary 是整批 search 的 summary。
	Summary correctnessSearchSummaryView
	// Window 是这次测量相对清理/老化窗口的位置。
	Window CorrectnessCleanupWindow
}

// CompareCleanup 核对缓存清理是否被如实报告，判定必须与 Whistle 的真实规则一致。
//
// 规则依据 contracts/whistle-2.10.9-get-data.md §11 与 lib/util/data-server.js:147-202：
//   - len<=N 什么都不做；len>=3N 的 tick 无条件删掉最旧的前缀、保留 2N 条（强制截断，是前缀）；
//   - 此外只要 len>N，每个 tick 都会删掉 endTime 早于 now-2min 的记录。老化看 endTime 而不是 id
//     顺序，所以老化开始后保留集不一定是“最新的连续后缀”，可能是任意位置出现缺口；
//   - 没有 endTime 的记录不会被时间老化，只有强制截断（或 6 分钟的 abort）才会处理。
//
// 因此这里不要求严格连续后缀，只保留与规则一致、且落在读取层责任内的硬门槛：
//  1. 同一快照内桶计数、桶条目与整批 matchedCount 互相一致（不漏不重、summary 不夸大）；
//  2. 至少清掉 reqCacheSize 条（保留量 <= total-N），且老化开始前保留量不少于 2N——即使删的是
//     最旧的一端，也不会少删或多删到破坏这个区间；
//  3. 老化开始前最新一个桶必须完整：前缀截断不会删到新记录，“新记录被删、老记录还在”要报出来；
//  4. summary 的 returnedCount/truncated/pushdown/coverage/completeness 如实。
//
// 保留集里的缺口（按 endTime 老化或并发注册顺序错位造成）不是硬门槛：Whistle 的 ids 顺序是注册
// 顺序，并发发送时它与账本桶号顺序本来就可能不一致。这类事实由调用方写进 Notes/Finding。
func CompareCleanup(scenario string, view CorrectnessCleanupView, sessionID string, out *CorrectnessCheck) {
	if len(view.BucketCounts) == 0 || view.BucketSize <= 0 || view.Total <= 0 || len(view.Present) != view.Total {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Field: "buckets",
			Expected: fmt.Sprintf("至少一个桶，且 Present 长度等于 Total(%d)", view.Total),
			Actual:   fmt.Sprintf("buckets=%d bucketSize=%d present=%d", len(view.BucketCounts), view.BucketSize, len(view.Present)),
			Contract: contractCommand + " §3.2",
		})
		return
	}
	buckets := len(view.BucketCounts)
	presentCounts := make([]int, buckets)
	for index, present := range view.Present {
		if !present {
			continue
		}
		bucket := index / view.BucketSize
		if bucket < 0 || bucket >= buckets {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Field: fmt.Sprintf("present.%06d", index),
				Expected: "下标落在已统计的桶内", Actual: fmt.Sprintf("桶 %d 超出 %d 个桶", bucket, buckets),
				Contract: contractCommand + " §3.4",
			})
			continue
		}
		presentCounts[bucket]++
	}
	retained := 0
	for bucket, count := range view.BucketCounts {
		capacity := bucketCapacity(view.Total, view.BucketSize, bucket)
		if count < 0 || count > capacity {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Field: fmt.Sprintf("bucket.%04d.count", bucket),
				Expected: fmt.Sprintf("0..%d（账本桶容量）", capacity), Actual: fmt.Sprint(count),
				Contract: contractCommand + " §3.4 / " + contractGetData + " §11",
			})
		} else if presentCounts[bucket] != count {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Field: fmt.Sprintf("bucket.%04d.items", bucket),
				Expected: fmt.Sprintf("%d 条（桶 matchedCount）", count), Actual: fmt.Sprintf("%d 条", presentCounts[bucket]),
				Contract: contractCommand + " §3.4（matchedCount 与实际返回条目一致）",
			})
		}
		retained += count
	}
	if retained >= view.Total {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, Field: "cleanup",
			Expected: "至少清掉最旧的一部分记录",
			Actual:   fmt.Sprintf("全部 %d 条仍在缓存", retained),
			Contract: contractGetData + " §11（len>=3x reqCacheSize 时强制截断）",
		})
	}
	if view.CacheSize > 0 {
		if view.Total < correctnessWhistleOverflowRatio*view.CacheSize {
			// 强制截断要求 tick 上 len>=3N；账本条数本身不到 3N 时 Whistle 根本不会进这个分支，
			// 后面的保留量界与“最新桶完整”都失去依据，必须当成参数/规模问题而不是清理结果。
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Field: "total",
				Expected: fmt.Sprintf(">= %d（3x reqCacheSize，强制截断门槛）",
					correctnessWhistleOverflowRatio*view.CacheSize),
				Actual:   fmt.Sprint(view.Total),
				Contract: contractGetData + " §11 / Whistle 2.10.9 lib/util/data-server.js:176-183",
			})
		}
		// 上限对任何一次强制截断都成立：tick 上 len>=3N，至少删掉 len-2N>=N 条，之后再有新记录
		// 也只会让保留量增加，因此保留量 <= total-N。超过它说明没发生过截断或读到了过期数据。
		if upper := view.Total - view.CacheSize; retained > upper {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, Field: "retained.max",
				Expected: fmt.Sprintf("<= %d（total-reqCacheSize）", upper),
				Actual:   fmt.Sprint(retained),
				Contract: contractGetData + " §11 / Whistle 2.10.9 lib/util/data-server.js:176-183",
			})
		}
		if view.Window.BeforeAging() {
			// 老化开始前保留量下界：截断只删前缀，保留 2N 条，随后新记录只会加上去。
			if lower := correctnessWhistleRetainRatio * view.CacheSize; retained < lower {
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, Field: "retained.min",
					Expected: fmt.Sprintf(">= %d（2x reqCacheSize，老化开始前）", lower),
					Actual:   fmt.Sprint(retained),
					Contract: contractGetData + " §11（强制截断保留 2N 条）",
				})
			}
			newestBucket := buckets - 1
			missing := make([]string, 0, view.BucketSize)
			for slot := 0; slot < view.BucketSize; slot++ {
				index := newestBucket*view.BucketSize + slot
				if index >= view.Total {
					break
				}
				if !view.Present[index] {
					missing = append(missing, fmt.Sprintf("%06d", index))
				}
			}
			if len(missing) > 0 {
				out.addDiff(CorrectnessDiff{
					Scenario: scenario, Field: "retained.newest",
					Expected: fmt.Sprintf("最新一个桶（%d..%d）全部保留", newestBucket*view.BucketSize, view.Total-1),
					Actual:   fmt.Sprintf("%d 条缺失：%s", len(missing), strings.Join(missing, ",")),
					Contract: contractGetData + " §11（前缀截断，不删新记录）",
				})
			}
		}
	}
	minPresent, maxPresent, holes, shifted := -1, -1, 0, 0
	for index, present := range view.Present {
		if present {
			if minPresent < 0 {
				minPresent = index
			}
			maxPresent = index
			if index < view.Total-retained {
				// 保留集若是“最新的连续后缀”，所有保留下标都应 >= total-retained；低于它的保留记录
				// 只可能来自并发注册顺序错位（Whistle 的 ids 顺序是注册顺序），不是硬门槛但必须可见。
				shifted++
			}
			continue
		}
		if minPresent >= 0 {
			holes++
		}
	}
	mode := "老化开始前"
	if !view.Window.BeforeAging() {
		mode = "老化已开始（只断言上限与如实性）"
	}
	if minPresent < 0 {
		out.Notes = append(out.Notes, fmt.Sprintf(
			"清理快照：保留集为空（账本 %d 条，reqCacheSize=%d）；%s", view.Total, view.CacheSize, mode))
	} else {
		out.Notes = append(out.Notes, fmt.Sprintf(
			"清理快照：保留 %d/%d 条（reqCacheSize=%d），最早保留 index=%d、最新 index=%d，"+
				"最早保留之后 %d 处缺口，错位保留 %d 条；%s",
			retained, view.Total, view.CacheSize, minPresent, maxPresent, holes, shifted, mode))
	}
	// 期望的 matchedCount 取自桶计数（两个独立视图的交叉一致）；returnedCount/truncated/pushdown/
	// coverage 由 compareSearchSummary 按 retained 与 --limit 校对，summary 夸大任何一项都是差异。
	compareSearchSummary(scenario, "cleanup", retained, view.Summary.ReturnedCount,
		view.Limit, view.Summary, sessionID, out)
}

// CorrectnessReplayView 是一次 replay 的对账输入。
type CorrectnessReplayView struct {
	// ExitCode 是命令退出码。
	ExitCode int
	// ErrorCode 与 RejectReason 是失败 envelope 的错误码与 details.reason。
	ErrorCode    string
	RejectReason string
	// Mode、Dispatched、SourceTrafficID 是成功 data 的字段。
	Mode            string
	Dispatched      bool
	SourceTrafficID string
	// RequestMethod 与 RequestURL 是重建请求事实。
	RequestMethod string
	RequestURL    string
	// StatusCode 是回包状态码。
	StatusCode *int
	// ResponseHeaders 与 ResponseBody 是回包投影。
	ResponseHeaders *correctnessHeadersView
	ResponseBody    *correctnessBodyView
	// ReceiptsBefore 与 ReceiptsAfter 是 fixture 对该 ID 的到达次数。
	ReceiptsBefore int
	ReceiptsAfter  int
	// NewReceipt 是本次 replay 在 fixture 侧的新到达（成功时）。
	NewReceipt *CorrectnessReceipt
}

// CompareReplay 核对一次 replay 是否符合发送前复核与保真规则。
func CompareReplay(scenario string, c CorrectnessCase, decision CorrectnessReplayDecision,
	trafficID string, view CorrectnessReplayView, out *CorrectnessCheck,
) {
	out.Compared++
	if !decision.Supported {
		if view.ExitCode == 0 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "exitCode",
				Expected: "非零（不可重放）", Actual: "0", Contract: decision.Contract,
			})
		}
		if view.ErrorCode != "TRAFFIC_SOURCE_INCOMPLETE" {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "error.code",
				Expected: "TRAFFIC_SOURCE_INCOMPLETE", Actual: view.ErrorCode, Contract: decision.Contract,
			})
		}
		if view.RejectReason != decision.RejectReason {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "error.reason",
				Expected: decision.RejectReason, Actual: view.RejectReason, Contract: decision.Contract,
			})
		}
		if view.ReceiptsAfter != view.ReceiptsBefore {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "fixture.receipts",
				Expected: fmt.Sprintf("%d（不得发出请求）", view.ReceiptsBefore),
				Actual:   fmt.Sprint(view.ReceiptsAfter), Contract: contractCommand + " §5.2",
			})
		}
		return
	}
	if view.ExitCode != 0 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "exitCode",
			Expected: "0", Actual: fmt.Sprint(view.ExitCode), Contract: decision.Contract,
		})
		return
	}
	if view.Mode != "wait" || !view.Dispatched || view.SourceTrafficID != trafficID {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "mode",
			Expected: fmt.Sprintf("wait dispatched=true sourceTrafficId=%s", trafficID),
			Actual:   fmt.Sprintf("%s dispatched=%t sourceTrafficId=%s", view.Mode, view.Dispatched, view.SourceTrafficID),
			Contract: contractCommand + " §5.4",
		})
	}
	if view.RequestMethod != c.Method {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "request.method",
			Expected: c.Method, Actual: view.RequestMethod, Contract: contractCommand + " §5.2",
		})
	}
	if view.RequestURL != c.IDURL() {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "request.url",
			Expected: c.IDURL(), Actual: view.RequestURL, Contract: contractCommand + " §5.2",
		})
	}
	if view.ReceiptsAfter != view.ReceiptsBefore+1 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "fixture.receipts",
			Expected: fmt.Sprint(view.ReceiptsBefore + 1), Actual: fmt.Sprint(view.ReceiptsAfter),
			Contract: contractCompose + " §2.1（wait 模式真实发出请求）",
		})
	}
	if view.NewReceipt != nil {
		compareReplayReceipt(scenario, c, trafficID, *view.NewReceipt, out)
	} else if view.ReceiptsAfter > view.ReceiptsBefore {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "fixture.receipt",
			Expected: "新到达请求事实", Actual: "<missing>", Contract: contractCompose + " §2.1",
		})
	}
	if view.StatusCode == nil || *view.StatusCode != c.ExpectStatus {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "statusCode",
			Expected: fmt.Sprint(c.ExpectStatus), Actual: correctnessOptionalInt(view.StatusCode),
			Contract: contractCompose + " §2.1",
		})
	}
	// 回包正文：fixture 的应答正文（小正文，不经 gzip/截断路径）。204 没有正文。
	if c.ExpectStatus == 204 {
		if view.ResponseBody == nil || (view.ResponseBody.State != "absent" &&
			view.ResponseBody.State != "empty") {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "response.body.state",
				Expected: "absent 或 empty（204）", Actual: correctnessBodyState(view.ResponseBody),
				Contract: contractModel + " §3.6",
			})
		}
	} else if view.ResponseBody == nil {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "response.body",
			Expected: "存在（默认 --select 包含 res.body）", Actual: "<missing>",
			Contract: contractCommand + " §5.4",
		})
	} else {
		bytes, err := view.ResponseBody.decoded()
		if err != nil || string(bytes) != string(c.Response.RecordedBody) {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "response.body.sha256",
				Expected: sha256Hex(c.Response.RecordedBody), Actual: correctnessBodySHA(view.ResponseBody),
				Contract: contractCompose + " §2.1 / " + contractModel + " §5.2",
			})
		}
	}
	if view.ResponseHeaders != nil {
		compareHeaderBlock(scenario, c, "response", contractCompose+" §2.1",
			c.Response.Headers, view.ResponseHeaders.Headers, out)
	}
}

// correctnessBodyState 渲染可空正文状态。
func correctnessBodyState(body *correctnessBodyView) string {
	if body == nil {
		return "<missing>"
	}
	return body.State
}

// correctnessBodySHA 渲染可空正文摘要。
func correctnessBodySHA(body *correctnessBodyView) string {
	if body == nil {
		return "<missing>"
	}
	bytes, err := body.decoded()
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return sha256Hex(bytes)
}

// compareReplayReceipt 核对 replay 在 fixture 侧的新到达。
func compareReplayReceipt(scenario string, c CorrectnessCase, trafficID string,
	receipt CorrectnessReceipt, out *CorrectnessCheck,
) {
	if receipt.Method != c.Method {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "replay.method",
			Expected: c.Method, Actual: receipt.Method, Contract: contractCompose + " §3",
		})
	}
	if receipt.Path != c.Path || receipt.Query != c.Query {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "replay.url",
			Expected: c.Path + "?" + c.Query, Actual: receipt.RequestURI,
			Contract: contractCompose + " §3（路径与 query 保真）",
		})
	}
	// 重放发送的是记录里的请求正文字节（非 gzip 时等于线上字节）。
	expectedBody := c.RecordedRequestBody
	if expectedBody == nil && len(c.WireBody) == 0 {
		expectedBody = nil
	}
	if receipt.BodyBytes != len(expectedBody) || receipt.BodySHA256 != sha256Hex(expectedBody) {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "replay.body",
			Expected: fmt.Sprintf("%d bytes sha=%s", len(expectedBody), sha256Hex(expectedBody)[:12]),
			Actual:   fmt.Sprintf("%d bytes sha=%s", receipt.BodyBytes, receipt.BodySHA256[:12]),
			Contract: contractCompose + " §3（正文保真）",
		})
	}
	order, grouped := correctnessGroupExpectedHeaders(c.RequestHeaders)
	for _, name := range order {
		values := receipt.Header(name)
		if len(values) == 0 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "replay.headers." + name,
				Expected: correctnessJoinValues(grouped[name]), Actual: "<missing>", Contract: contractCompose + " §3",
			})
			continue
		}
		if matched, _ := correctnessHeaderValuesMatch(grouped[name], values); !matched {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, TrafficID: trafficID, Field: "replay.headers." + name,
				Expected: correctnessJoinValues(grouped[name]), Actual: correctnessJoinValues(values),
				Contract: contractCompose + " §3",
			})
		}
	}
}

// CompareTransport 核对“账本声称发出的请求”与“fixture 实际收到的请求”。
//
// 它先证明 harness 自己没发错：方法、路径、query、正文摘要与账本设置的头必须在 fixture 侧逐项一致。
// 只有这一步通过，后续 w2x 记录差异才能归因到产品而不是 harness。
func CompareTransport(scenario string, c CorrectnessCase, receipts []CorrectnessReceipt, out *CorrectnessCheck) {
	out.Expected++
	if len(receipts) != 1 {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "fixture.receipts",
			Expected: "1（原请求）", Actual: fmt.Sprint(len(receipts)),
			Contract: contractCompose + " §2.1",
		})
	}
	if len(receipts) == 0 {
		return
	}
	receipt := receipts[0]
	out.Compared++
	if receipt.Method != c.Method {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "transport.method",
			Expected: c.Method, Actual: receipt.Method, Contract: contractGetData + " §7",
		})
	}
	if receipt.Path != c.Path || receipt.Query != c.Query {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "transport.url",
			Expected: c.Path + "?" + c.Query, Actual: receipt.RequestURI, Contract: contractGetData + " §7",
		})
	}
	forwarded := c.ForwardedBody()
	if len(forwarded) != len(c.WireBody) {
		// GET/HEAD/OPTIONS/CONNECT 带正文：Whistle 不转发，fixture 收到 0 字节。这是源码事实，
		// 不是 harness 发错，也不是产品缺陷；显式记录成已声明差异。
		out.addExpectedDifference(CorrectnessExpectedDifference{
			ID: "get-body-not-forwarded", Shape: c.Shape, Field: "transport.body",
			Expectation: fmt.Sprintf("%d 字节线上正文不会到达上游", len(c.WireBody)),
			Observed:    fmt.Sprintf("fixture 收到 %d 字节", receipt.BodyBytes),
			Contract:    contractRequestBody + " / " + contractCompose + " §3",
		})
	}
	if receipt.BodyBytes != len(forwarded) || receipt.BodySHA256 != sha256Hex(forwarded) {
		out.addDiff(CorrectnessDiff{
			Scenario: scenario, CaseID: c.ID, Field: "transport.body",
			Expected: fmt.Sprintf("%d bytes sha=%s", len(forwarded), sha256Hex(forwarded)[:12]),
			Actual:   fmt.Sprintf("%d bytes sha=%s", receipt.BodyBytes, receipt.BodySHA256[:12]),
			Contract: contractRequestBody + " / " + contractCompose + " §4（线上字节与记录字节不同）",
		})
	}
	order, grouped := correctnessGroupExpectedHeaders(c.RequestHeaders)
	for _, name := range order {
		values := receipt.Header(name)
		if len(values) == 0 {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: "transport.headers." + name,
				Expected: correctnessJoinValues(grouped[name]), Actual: "<missing>",
				Contract: contractModel + " §3.5",
			})
			continue
		}
		if matched, joined := correctnessHeaderValuesMatch(grouped[name], values); !matched {
			out.addDiff(CorrectnessDiff{
				Scenario: scenario, CaseID: c.ID, Field: "transport.headers." + name,
				Expected: correctnessJoinValues(grouped[name]), Actual: correctnessJoinValues(values),
				Contract: contractModel + " §3.5",
			})
		} else if joined {
			out.addExpectedDifference(CorrectnessExpectedDifference{
				ID: "transport-duplicate-header-join", Shape: c.Shape, Field: "transport.headers." + name,
				Expectation: correctnessJoinValues(grouped[name]),
				Observed:    correctnessJoinValues(values),
				Contract:    contractCompose + " §3（Node 把重复 header 连接成单值）",
			})
		}
	}
}
