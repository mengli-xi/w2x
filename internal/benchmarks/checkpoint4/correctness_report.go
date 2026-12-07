package checkpoint4

// 本文件是采集正确性 harness 的报告 schema、模板骨架与序列化。
//
// 与检查点 4/5 共用底层类型（Environment、LoadAverage、CleanupReport、Invariant、Finding、
// writeFileAtomic），但报告文件、字段集合与判定口径独立：正确性报告的核心是差异清单，不是性能数值。
//
// 形状约束：
//   - template/smoke/full 共享同一套字段，模板里所有计数是 0、状态是 skipped；
//   - 差异清单与预期差异表必须同时存在：前者是失败证据，后者是“为什么某些差异合法”的审计面；
//   - 未收敛的形态进 OpenQuestions，不能混进 Diffs 假装通过。

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
)

// CorrectnessReportSchemaVersion 是报告 JSON 的 schema 版本。
const CorrectnessReportSchemaVersion = 1

// CorrectnessReportKind 是报告文件的固定种类标识。
const CorrectnessReportKind = "checkpoint5-correctness-benchmark"

// CorrectnessParameters 是本次运行实际生效的规模。
type CorrectnessParameters struct {
	// Records 是每个并发档位的批量请求数。
	Records int `json:"records"`
	// Concurrency 是并发档位。
	Concurrency []int `json:"concurrency"`
	// CleanupRecords 是清理场景的请求数。
	CleanupRecords int `json:"cleanupRecords"`
	// NoiseRatePerSecond 是 wait 场景的背景噪声速率（含缩放）。
	NoiseRatePerSecond float64 `json:"noiseRatePerSecond"`
	// WaitTimeoutMs、ReadyTimeoutMs、CleanupTimeoutMs、CommandTimeoutMs 是各阶段上限。
	WaitTimeoutMs    int64 `json:"waitTimeoutMs"`
	ReadyTimeoutMs   int64 `json:"readyTimeoutMs"`
	CleanupTimeoutMs int64 `json:"cleanupTimeoutMs"`
	CommandTimeoutMs int64 `json:"commandTimeoutMs"`
	// KillTimeoutMs 是 `session kill` 上限。
	KillTimeoutMs int64 `json:"killTimeoutMs"`
	// SearchLimit 是批量 search 的 --limit。
	SearchLimit int `json:"searchLimit"`
	// ScenarioFilter 是本次选择的场景；空表示全部。
	ScenarioFilter []string `json:"scenarioFilter"`
	// Smoke 表示冒烟模式。
	Smoke bool `json:"smoke"`
	// KeepRoot 表示是否保留临时目录（失败时总是保留）。
	KeepRoot bool `json:"keepRoot"`
	// NoiseScale 是噪声缩放。
	NoiseScale float64 `json:"noiseScale"`
	// SearchCacheSize、CleanupCacheSize、WaitCacheSize、ReplayCacheSize 是各场景 reqCacheSize。
	SearchCacheSize  int `json:"searchCacheSize"`
	CleanupCacheSize int `json:"cleanupCacheSize"`
	WaitCacheSize    int `json:"waitCacheSize"`
	ReplayCacheSize  int `json:"replayCacheSize"`
	// CorpusShapes 是完整语料形状。
	CorpusShapes []string `json:"corpusShapes"`
	// BulkShapes 是批量发送形状。
	BulkShapes []string `json:"bulkShapes"`
	// CleanupShapes 是清理场景形状。
	CleanupShapes []string `json:"cleanupShapes"`
	// ReplayShapeSampling 是成功 replay 抽样的形状。
	ReplayShapeSampling []string `json:"replayShapeSampling"`
	// Root 是保留时的临时目录。
	Root string `json:"root,omitempty"`
}

// CorrectnessCoverageRow 是覆盖矩阵的一行。
type CorrectnessCoverageRow struct {
	// Dimension 是维度（method/request body/response body/status/behavior/header）。
	Dimension string `json:"dimension"`
	// Value 是该维度的一个取值。
	Value string `json:"value"`
	// Shapes 是覆盖它的语料形状。
	Shapes []string `json:"shapes"`
	// Evidence 是证明方式。
	Evidence string `json:"evidence"`
}

// CorrectnessExpectedDifferenceSpec 是预期差异表的一行（静态口径，不是测量值）。
type CorrectnessExpectedDifferenceSpec struct {
	// ID 是稳定标识。
	ID string `json:"id"`
	// Shape 是适用形状。
	Shape string `json:"shape"`
	// Field 是字段路径。
	Field string `json:"field"`
	// Expectation 是账本声明的期望。
	Expectation string `json:"expectation"`
	// Contract 是依据章节。
	Contract string `json:"contract"`
	// Status 是 enforced/uncertain/not-covered。
	Status string `json:"status"`
	// Note 是补充说明。
	Note string `json:"note,omitempty"`
}

// CorrectnessOpenQuestionBranch 是一条未收敛分支的实际观察。
type CorrectnessOpenQuestionBranch struct {
	// Body 是观察到的正文分支（empty/unavailable/...）。
	Body string `json:"body"`
	// State 与 Completeness 是记录级结论。
	State        string `json:"state"`
	Completeness string `json:"completeness"`
	// Count 是同一分支出现次数。
	Count int `json:"count"`
}

// CorrectnessOpenQuestion 是一条需要宿主机确认的未收敛事实。
type CorrectnessOpenQuestion struct {
	// ID 是稳定标识。
	ID string `json:"id"`
	// Question 是要确认的问题。
	Question string `json:"question"`
	// Evidence 是观察到的证据。
	Evidence string `json:"evidence"`
	// Observed 是实际分支计数（一行摘要）。
	Observed string `json:"observed,omitempty"`
	// Branches 是每种分支的正文/state/completeness 明细。
	Branches []CorrectnessOpenQuestionBranch `json:"branches"`
	// Contract 是相关契约章节。
	Contract string `json:"contract"`
}

// CorrectnessScenarioReport 是一个场景的对账结果。
type CorrectnessScenarioReport struct {
	// ID、Title、Description、Expected 来自场景定义。
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Expected    string `json:"expected"`
	// Status 是 ok/failed/skipped。
	Status string `json:"status"`
	// Measured 表示真的进入测量阶段。
	Measured bool `json:"measured"`
	// Reason 是 failed/skipped 原因。
	Reason string `json:"reason,omitempty"`
	// StartedAt 与 FinishedAt、DurationMs 是场景耗时。
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	DurationMs int64  `json:"durationMs"`
	// RequestCacheSize 是本次 Session 的 reqCacheSize。
	RequestCacheSize int `json:"requestCacheSize"`
	// Sent 是 harness 发出的请求数；FixtureReceived 是 fixture 收到的该场景请求数。
	Sent            int64 `json:"sent"`
	FixtureReceived int64 `json:"fixtureReceived"`
	// FixtureUnknown 是 fixture 收到但不在账本里的请求数（背景噪声）。
	FixtureUnknown int64 `json:"fixtureUnknown"`
	// Checks 是按类型分组的对账结果。
	Checks []CorrectnessCheck `json:"checks"`
	// Diffs 是全部差异的扁平副本（硬门槛只看它）。
	Diffs []CorrectnessDiff `json:"diffs"`
	// Cleanup 是 session kill 与残留检查。
	Cleanup CleanupReport `json:"cleanup"`
	// LoadAverage 是场景窗口的负载采样。
	LoadAverage LoadAverage `json:"loadAverage"`
	// Findings 是只记录、不自动修复的事实。
	Findings []Finding `json:"findings"`
}

// CorrectnessReport 是一次 harness 运行的完整结果。
type CorrectnessReport struct {
	SchemaVersion       int                                 `json:"schemaVersion"`
	Kind                string                              `json:"kind"`
	Status              string                              `json:"status"`
	StartedAt           string                              `json:"startedAt"`
	FinishedAt          string                              `json:"finishedAt"`
	Environment         Environment                         `json:"environment"`
	Parameters          CorrectnessParameters               `json:"parameters"`
	Scenarios           []CorrectnessScenarioReport         `json:"scenarios"`
	Coverage            []CorrectnessCoverageRow            `json:"coverage"`
	ExpectedDifferences []CorrectnessExpectedDifferenceSpec `json:"expectedDifferences"`
	Invariants          []Invariant                         `json:"invariants"`
	Findings            []Finding                           `json:"findings"`
	OpenQuestions       []CorrectnessOpenQuestion           `json:"openQuestions"`
	Limitations         []string                            `json:"limitations"`
	Error               string                              `json:"error,omitempty"`
}

// WriteCorrectnessReport 原子地把报告写到 path。
func WriteCorrectnessReport(path string, report CorrectnessReport) error {
	if path == "" {
		return errors.New("correctness: report path is required")
	}
	data, err := MarshalCorrectnessReport(report)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data)
}

// MarshalCorrectnessReport 规范化并序列化报告。
func MarshalCorrectnessReport(report CorrectnessReport) ([]byte, error) {
	normalizeCorrectnessReport(&report)
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// normalizeCorrectnessReport 补齐 nil 集合，保证 JSON 形状稳定。
func normalizeCorrectnessReport(report *CorrectnessReport) {
	if report.Scenarios == nil {
		report.Scenarios = []CorrectnessScenarioReport{}
	}
	if report.Coverage == nil {
		report.Coverage = []CorrectnessCoverageRow{}
	}
	if report.ExpectedDifferences == nil {
		report.ExpectedDifferences = []CorrectnessExpectedDifferenceSpec{}
	}
	if report.Invariants == nil {
		report.Invariants = []Invariant{}
	}
	if report.Findings == nil {
		report.Findings = []Finding{}
	}
	if report.OpenQuestions == nil {
		report.OpenQuestions = []CorrectnessOpenQuestion{}
	}
	if report.Limitations == nil {
		report.Limitations = []string{}
	}
	if report.Environment.Notes == nil {
		report.Environment.Notes = []string{}
	}
	if report.Environment.LoadAverage.Samples == nil {
		report.Environment.LoadAverage.Samples = []LoadSample{}
	}
	if report.Parameters.Concurrency == nil {
		report.Parameters.Concurrency = []int{}
	}
	if report.Parameters.ScenarioFilter == nil {
		report.Parameters.ScenarioFilter = []string{}
	}
	if report.Parameters.CorpusShapes == nil {
		report.Parameters.CorpusShapes = []string{}
	}
	if report.Parameters.BulkShapes == nil {
		report.Parameters.BulkShapes = []string{}
	}
	if report.Parameters.CleanupShapes == nil {
		report.Parameters.CleanupShapes = []string{}
	}
	if report.Parameters.ReplayShapeSampling == nil {
		report.Parameters.ReplayShapeSampling = []string{}
	}
	for index := range report.OpenQuestions {
		if report.OpenQuestions[index].Branches == nil {
			report.OpenQuestions[index].Branches = []CorrectnessOpenQuestionBranch{}
		}
	}
	for index := range report.Scenarios {
		scenario := &report.Scenarios[index]
		if scenario.Checks == nil {
			scenario.Checks = []CorrectnessCheck{}
		}
		if scenario.Diffs == nil {
			scenario.Diffs = []CorrectnessDiff{}
		}
		if scenario.Findings == nil {
			scenario.Findings = []Finding{}
		}
		if scenario.Cleanup.IdentityChecks == nil {
			scenario.Cleanup.IdentityChecks = []IdentityCheck{}
		}
		if scenario.Cleanup.ResidualArtifacts == nil {
			scenario.Cleanup.ResidualArtifacts = []string{}
		}
		if scenario.Cleanup.ReceiptResources == nil {
			scenario.Cleanup.ReceiptResources = map[string]string{}
		}
		if scenario.Cleanup.Notes == nil {
			scenario.Cleanup.Notes = []string{}
		}
		if scenario.LoadAverage.Samples == nil {
			scenario.LoadAverage.Samples = []LoadSample{}
		}
		for checkIndex := range scenario.Checks {
			check := &scenario.Checks[checkIndex]
			if check.Diffs == nil {
				check.Diffs = []CorrectnessDiff{}
			}
			if check.ExpectedDifferences == nil {
				check.ExpectedDifferences = []CorrectnessExpectedDifference{}
			}
			if check.Notes == nil {
				check.Notes = []string{}
			}
		}
	}
}

// CorrectnessDefaultExpectedDifferences 返回预期差异表。
//
// 这些行是代码里实际使用的判定口径（比较器通过账本的 Expect* 与 uncertain 分支落实），表本身用于
// 报告与人工复核；status=enforced 的行一旦不成立就是差异，uncertain 的行会把实际分支写进
// OpenQuestions，not-covered 的行是已知未覆盖的形状。
func CorrectnessDefaultExpectedDifferences() []CorrectnessExpectedDifferenceSpec {
	return []CorrectnessExpectedDifferenceSpec{
		{
			ID: "head-no-response-body", Shape: string(shapeHeadText), Field: "response.body.state",
			Expectation: "absent，且不产生 body-missing",
			Contract:    contractModel + " §3.6 / " + contractGetData + " §10",
			Status:      "enforced",
		},
		{
			ID: "status-204-no-response-body", Shape: string(shapeDeleteEmpty) + ", " + string(shapeOptionsEmpty),
			Field: "response.body.state", Expectation: "absent，且不产生 body-missing",
			Contract: contractModel + " §3.6", Status: "enforced",
		},
		{
			ID: "gzip-request-stored-decompressed", Shape: string(shapePostGzipRequest), Field: "request.body",
			Expectation: "记录的是解压后的字节；sha256 按解压结果比较",
			Contract:    contractCompose + " §4（探针 gzip_request_body_is_stored_decompressed）",
			Status:      "enforced",
		},
		{
			ID: "gzip-response-stored-decompressed", Shape: string(shapePostGzipRequest), Field: "response.body",
			Expectation: "记录的是解压后的字节；gzip 正文可能晚于 endTime，detail 有界重读",
			Contract:    contractGetData + " §6 / §15.4（C4 gzip 晚到）",
			Status:      "enforced",
		},
		{
			ID: "request-over-whistle-limit-unavailable", Shape: string(shapePostOverLimit), Field: "request.body",
			Expectation: "unavailable + body-missing（Whistle 整段丢弃正文，只留 req.size）",
			Contract:    contractGetData + " §10（请求侧 1 MiB 上限）",
			Status:      "enforced",
		},
		{
			ID: "response-over-whistle-limit-unavailable", Shape: string(shapeGetResponseOver), Field: "response.body",
			Expectation: "unavailable + body-missing（Whistle 整段丢弃正文，只留 res.size）",
			Contract:    contractGetData + " §10（响应侧 1 MiB 上限）",
			Status:      "enforced",
		},
		{
			ID: "get-with-body-record-unavailable", Shape: string(shapeGetWithBody), Field: "request.body",
			Expectation: "unavailable + body-missing：Whistle 不转发也不记录 GET 正文，w2x 因 Content-Length>0 如实标不完整",
			Contract:    contractRequestBody + " / " + contractModel + " §3.6",
			Status:      "enforced",
		},
		{
			ID: "get-with-body-not-forwarded", Shape: string(shapeGetWithBody), Field: "transport.body",
			Expectation: "fixture 收到 0 字节请求正文",
			Contract:    contractRequestBody + " / " + contractCompose + " §3（探针 methods_decide_whether_body_is_sent）",
			Status:      "enforced",
		},
		{
			ID: "aborted-mid-response", Shape: string(shapeGetAborted), Field: "state",
			Expectation: "state=aborted、statusCode 仍是 200、响应正文 unavailable + body-missing",
			Contract:    contractGetData + " §8（上游在响应头之后断开）",
			Status:      "enforced",
		},
		{
			ID: "duplicate-header-node-join", Shape: string(shapeHeaderVariants), Field: "*.headers.<name>",
			Expectation: "同名多值头可以分别成条，也可以是单条 \"a, b\"",
			Contract:    contractCompose + " §3（探针 duplicate_request_headers_survive_replay）",
			Status:      "enforced",
		},
		{
			ID: "header-raw-name-fallback", Shape: string(shapeHeaderVariants), Field: "*.headers.<name>.originalName",
			Expectation: "mixed-case 拼写被保留；rawHeaderNames 缺失时回退观察拼写（事实，不判失败）",
			Contract:    contractGetData + " §14.3",
			Status:      "enforced",
		},
		{
			ID:          "zero-length-body-recorded-empty",
			Shape:       string(shapePostEmpty) + ", " + string(shapeDeleteEmpty) + ", " + string(shapeGetEmptyResponse) + ", " + string(shapeGetRedirect),
			Field:       "request/response.body.state",
			Expectation: "empty + complete（修复 cp5-emptybody 后；修复合入前 harness 会失败，这是预期的）",
			Contract:    contractModel + " §3.6（零长正文）",
			Status:      "enforced",
			Note:        "宿主机实测 Whistle 写 body:false + size:0；w2x 曾误判 unavailable + incomplete",
		},
		{
			ID: "capture-3mib-truncation-unreachable", Shape: "all",
			Field: "response.body.state", Expectation: "本 harness 不触发 w2x 的 3 MiB 截断（Whistle 1 MiB 上限先丢弃正文）",
			Contract: contractModel + " §3.6 / " + contractGetData + " §10",
			Status:   "not-covered",
			Note:     "触发 3 MiB 截断需要 enable://bigData 规则（16 MiB 保留），本工作包未纳入语料",
		},
		{
			ID: "replay-2mib-early-response", Shape: "replay", Field: "response.body.state",
			Expectation: "重放回包超过 2 MiB 时只证明前缀（truncated，totalBytes=null）",
			Contract:    contractCompose + " §2.3",
			Status:      "not-covered",
			Note:        "默认 replay 抽样只选小正文形状，避免把 composer 的 2 MiB 提前回包当成正文不一致",
		},
	}
}

// CorrectnessCoverageMatrix 返回覆盖矩阵（由语料定义推导，避免文档与实现漂移）。
func CorrectnessCoverageMatrix() []CorrectnessCoverageRow {
	return []CorrectnessCoverageRow{
		{Dimension: "method", Value: "GET", Shapes: []string{string(shapeGetText), string(shapeGetWithBody)},
			Evidence: "detail 的 summary.method 与账本逐条比较"},
		{Dimension: "method", Value: "POST", Shapes: []string{string(shapePostText), string(shapePostBinary), string(shapePostGzipRequest)},
			Evidence: "detail 的 summary.method 与账本逐条比较"},
		{Dimension: "method", Value: "PUT / DELETE / HEAD / OPTIONS",
			Shapes:   []string{string(shapePut64KiB), string(shapeDeleteEmpty), string(shapeHeadText), string(shapeOptionsEmpty)},
			Evidence: "同上；HEAD/204 的响应正文按契约 absent"},
		{Dimension: "request body", Value: "GET 带正文（Whistle 视为无正文）",
			Shapes:   []string{string(shapeGetWithBody)},
			Evidence: "fixture 收到 0 字节列为预期差异；记录按 unavailable + body-missing 比较"},
		{Dimension: "request body", Value: "empty / 300 B text / 64 KiB / 1 MiB-1 KiB / binary(0x00+非 UTF-8) / gzip / over 1 MiB",
			Shapes: []string{string(shapePostEmpty), string(shapePostText), string(shapePut64KiB), string(shapePost1MiB),
				string(shapePostBinary), string(shapePostGzipRequest), string(shapePostOverLimit)},
			Evidence: "detail 的 req.body sha256/length/state/completeness 与账本比较"},
		{Dimension: "response body", Value: "empty / text / JSON / binary / gzip / chunked / 近 1 MiB / 超 1 MiB",
			Shapes: []string{string(shapeGetEmptyResponse), string(shapeGetText), string(shapeGetServerError),
				string(shapePostBinary), string(shapePostGzipRequest), string(shapePut64KiB),
				string(shapeGetResponseNear), string(shapeGetResponseOver)},
			Evidence: "detail 的 res.body sha256/length/state 与账本比较；超限按契约 unavailable"},
		{Dimension: "status", Value: "200 / 204 / 301 / 404 / 500",
			Shapes: []string{string(shapeGetText), string(shapeDeleteEmpty), string(shapeGetRedirect),
				string(shapeGetNotFound), string(shapeGetServerError)},
			Evidence: "search 与 detail 的 status 与账本比较"},
		{Dimension: "behavior", Value: "2 s 慢响应 / 上游中途断开",
			Shapes:   []string{string(shapeGetSlow), string(shapeGetAborted)},
			Evidence: "慢响应只影响耗时；中断按 state=aborted 与 body-missing 比较"},
		{Dimension: "headers", Value: "自定义头 / 同名多值 / 大小写不同",
			Shapes:   []string{string(shapeHeaderVariants), "所有形状的 X-W2XC-Case"},
			Evidence: "headers.entries 的小写名与值逐项比较；rawHeaderNames 回退作为事实记录"},
	}
}

// defaultCorrectnessMetricNotes 是口径说明。
func defaultCorrectnessMetricNotes() []string {
	return []string{
		"All comparisons are against the truth ledger built before sending; the comparator never derives expectations from the CLI output.",
		"Body equality is sha256 + byte length computed from the projected body (utf8 or base64 decoded).",
		"Only ledger headers are compared: Whistle/Node adds Host, Accept-Encoding, Connection and similar headers that are not part of the request surface under test.",
		"Search completeness counts distinct URLs per batch; detail fidelity compares method, URL, status, headers, body, state and completeness.",
		"Expected differences are declared in code with a contract section; anything else is a hard-gate diff.",
	}
}

// defaultCorrectnessLimitations 是每份报告都成立的限制。
func defaultCorrectnessLimitations() []string {
	return []string{
		"Single host, single Whistle 2.10.9 instance per scenario; results are not a cross-machine claim.",
		"HTTP-only fixture traffic through the Session proxy; no HTTPS MITM, SSE, WebSocket or CONNECT tunnels.",
		"Bodies above Whistle's 1 MiB per-side retention limit are expected to be dropped whole; w2x's 3 MiB truncation path needs enable://bigData and is not covered.",
		"Whistle does not forward request bodies for GET/HEAD/OPTIONS/CONNECT (lib/util/common.js:1647-1660), so the fixture receipt for get-with-body is expected to be empty while the record is incomplete + body-missing.",
		"Zero-length bodies (POST/DELETE empty request, 200/301 empty response) must be recorded as empty + complete; a run against a build before the cp5-emptybody fix fails by design.",
		"The fixture records method/URL/headers/body sha256+length only; request bodies are not retained by the harness.",
		"Background noise in the wait scenario uses the same fixture but a different path prefix, so it never enters the target ledger.",
		"Cache cleanup runs under two independent Whistle rules (lib/util/data-server.js:18-24,147-203): forced truncation (len>=3x reqCacheSize, keeps 2x) and endTime ageing (anything older than 2 minutes, whatever its id order). The snapshot is therefore taken right after the truncation tick and before sendStarted+2min, and its bucket counts, bucket items and whole matchedCount must agree; when the measurement does end up inside the ageing window the retained-count lower bound and the newest-bucket gate are dropped and the report says so.",
		"Per-ID search/detail calls are separate CLI processes; their process startup is part of the run time, not of the correctness claim.",
		"The repository sandbox cannot execute /bin/ps or bind local ports, so a template/pending report is not a measurement.",
		"When a run fails or -keep is set, the temporary root is preserved and its path is recorded in the JSON report.",
	}
}

// BuildCorrectnessOpenQuestions 把不确定分支的观察汇总成待确认问题。
//
// 同一个 shape+field 的多个观察合并成一行，按稳定顺序输出；观察计数让协调者判断这不是偶发抖动。
func BuildCorrectnessOpenQuestions(differences []CorrectnessExpectedDifference) []CorrectnessOpenQuestion {
	type branch struct{ body, state, completeness string }
	type key struct{ shape, field string }
	counts := map[key]map[branch]int{}
	contracts := map[key]string{}
	expectations := map[key]string{}
	for _, difference := range differences {
		if !difference.Uncertain {
			continue
		}
		group := key{shape: difference.Shape, field: difference.Field}
		if counts[group] == nil {
			counts[group] = map[branch]int{}
		}
		observed := difference.Observed
		if observed == "" {
			observed = "<unknown>"
		}
		counts[group][branch{body: observed, state: difference.State, completeness: difference.Completeness}]++
		contracts[group] = difference.Contract
		expectations[group] = difference.Expectation
	}
	groups := make([]key, 0, len(counts))
	for group := range counts {
		groups = append(groups, group)
	}
	sort.Slice(groups, func(left, right int) bool {
		if groups[left].shape != groups[right].shape {
			return groups[left].shape < groups[right].shape
		}
		return groups[left].field < groups[right].field
	})
	questions := make([]CorrectnessOpenQuestion, 0, len(groups))
	for _, group := range groups {
		branches := make([]branch, 0, len(counts[group]))
		for item := range counts[group] {
			branches = append(branches, item)
		}
		sort.Slice(branches, func(left, right int) bool {
			if branches[left].body != branches[right].body {
				return branches[left].body < branches[right].body
			}
			if branches[left].state != branches[right].state {
				return branches[left].state < branches[right].state
			}
			return branches[left].completeness < branches[right].completeness
		})
		parts := make([]string, 0, len(branches))
		details := make([]CorrectnessOpenQuestionBranch, 0, len(branches))
		for _, item := range branches {
			parts = append(parts, fmt.Sprintf("%s (state=%s, %s) x%d",
				item.body, item.state, item.completeness, counts[group][item]))
			details = append(details, CorrectnessOpenQuestionBranch{
				Body: item.body, State: item.state, Completeness: item.completeness,
				Count: counts[group][item],
			})
		}
		questions = append(questions, CorrectnessOpenQuestion{
			ID: "uncertain-body-shape/" + group.shape + "/" + group.field,
			Question: "零长正文在 Whistle 记录里的线上形状（空 base64 还是 body:false）没有在契约中收敛；" +
				"body:false 会让必需正文按 body-missing 判成 incomplete。请确认这是否是预期行为。",
			Evidence: fmt.Sprintf("账本期望：%s；实际分支：%s", expectations[group], strings.Join(parts, ", ")),
			Observed: strings.Join(parts, ", "),
			Branches: details,
			Contract: contracts[group],
		})
	}
	return questions
}

// BuildCorrectnessTemplateReport 构造不含测量值的报告骨架。
//
// 场景、规模、覆盖矩阵与预期差异表都来自正式代码，模板不会与实现漂移；所有计数保持 0、状态 skipped。
func BuildCorrectnessTemplateReport(options CorrectnessOptions) CorrectnessReport {
	scenarios := SelectCorrectnessScenarios(options.Scenarios)
	reports := make([]CorrectnessScenarioReport, 0, len(scenarios))
	for _, scenario := range scenarios {
		reports = append(reports, CorrectnessScenarioReport{
			ID:               scenario.ID,
			Title:            scenario.Title,
			Description:      scenario.Description,
			Expected:         scenario.Expected,
			Status:           "skipped",
			Measured:         false,
			Reason:           "template only; run on a host with Whistle 2.10.9",
			RequestCacheSize: scenario.RequestCacheSize,
			Checks:           []CorrectnessCheck{},
			Diffs:            []CorrectnessDiff{},
			Findings:         []Finding{},
		})
	}
	return CorrectnessReport{
		SchemaVersion: CorrectnessReportSchemaVersion,
		Kind:          CorrectnessReportKind,
		Status:        StatusTemplate,
		Environment: Environment{
			Platform:  runtime.GOOS + "/" + runtime.GOARCH,
			GoVersion: runtime.Version(),
			Notes:     defaultCorrectnessMetricNotes(),
		},
		Parameters:          correctnessParameters(options),
		Scenarios:           reports,
		Coverage:            CorrectnessCoverageMatrix(),
		ExpectedDifferences: CorrectnessDefaultExpectedDifferences(),
		Invariants:          []Invariant{ResourceBaselineInvariant()},
		OpenQuestions:       []CorrectnessOpenQuestion{},
		Limitations:         defaultCorrectnessLimitations(),
	}
}

// WriteCorrectnessPlan 写出模板 JSON 与 Markdown，不启动任何进程。
func WriteCorrectnessPlan(options CorrectnessOptions) error {
	report := BuildCorrectnessTemplateReport(options)
	if err := WriteCorrectnessReport(options.OutPath, report); err != nil {
		return err
	}
	return writeCorrectnessMarkdown(options.MarkdownPath, report)
}

// writeCorrectnessMarkdown 原子写 Markdown 报告。
func writeCorrectnessMarkdown(path string, report CorrectnessReport) error {
	if path == "" {
		return fmt.Errorf("correctness: markdown path is required")
	}
	return writeFileAtomic(path, MarshalCorrectnessMarkdown(report))
}
