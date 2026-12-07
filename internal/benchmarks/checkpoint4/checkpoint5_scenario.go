package checkpoint4

// 本文件定义检查点 5 的性能场景与展开规则。
//
// 为什么放在 `internal/benchmarks/checkpoint4` 而不是新建包：检查点 5 需要的隔离环境、Whistle
// 副本插桩、进程表/`session stats` 采样、Session 生命周期与 kill 收尾、报告原子写全部已经在这里
// 实现。新建包只有两条路：把约一千行编排复制一份，或先把 checkpoint4 的 `runner`/`collector` 抽成
// 公共包再改一遍已交付代码。前者违反“不要复制一份”，后者把检查点 4 的报告路径暴露在无关重构风险
// 里。因此检查点 5 以同包新文件的方式扩展，入口仍是独立的 `scripts/benchmark/checkpoint5`，报告
// 文件与 Markdown 也是独立的（`checkpoint5-<日期>.json` / `checkpoint5.md`）。
//
// 职责边界：
//   - 场景清单、场景展开（时长/记录数/正文大小的冒烟缩放）与稳定 ID；
//   - 不启动任何进程、不读真实 Session、不包含测量值。
//
// 真实编排在同包的 `checkpoint5_run_unix.go`（`//go:build unix && benchmark`）。

import (
	"fmt"
	"time"
)

// 检查点 5 场景 ID（稳定标识，报告与命令行筛选都用它）。
const (
	// Scenario5BackgroundOnly 是“只有背景流量、没有 wait”的对照场景。
	Scenario5BackgroundOnly = "background-only"
	// Scenario5Search3000 是 reqCacheSize=3000、缓存灌满后的 search 延迟场景。
	Scenario5Search3000 = "search-cache-3000"
	// Scenario5Search10000 是 reqCacheSize=10000、缓存灌满后的 search 延迟场景。
	Scenario5Search10000 = "search-cache-10000"
	// Scenario5BodyRegex 是大正文（接近 Whistle 1 MiB 请求正文保留上限）下 body 正则的预算场景。
	Scenario5BodyRegex = "body-regex-budget"
	// Scenario5Detail 是小正文与 1 MiB 级正文的 detail 延迟场景。
	Scenario5Detail = "detail-latency"
	// Scenario5Soak 是反复起停 wait 的 soak。
	Scenario5Soak = "soak-wait-cycles"
)

// Checkpoint5SearchHotNeedle 是 search 下推场景里“只命中少数记录”的 URL 子串。
//
// 它来自灌数据时给每 HotEvery 条记录换的路径前缀（`/bench/seed/hot/<index>`）。针里不含 `i`，因此
// 一定能被 filter 包下推（traffic-filter.md §5.4 要求跳过 `i`）。
const Checkpoint5SearchHotNeedle = "bench/seed/hot"

// Checkpoint5BodyMarker 是 body 正则场景写入每条正文开头的标记。
//
// 标记本身是 harness 生成的固定文本，不含用户数据；它只用于让正则在正文里有一个确定的目标。
const Checkpoint5BodyMarker = "W2XN5BODY"

// SeedSpec 是灌缓存负载的配置。
type SeedSpec struct {
	// Records 是要写入的记录数（duration/正文大小之外的规模轴）。
	Records int `json:"records"`
	// BodyBytes 是每条请求的正文大小；0 表示没有正文。
	BodyBytes int `json:"bodyBytes"`
	// BodyMarker 是写进正文开头的标记（body filter 场景需要）。
	BodyMarker string `json:"bodyMarker,omitempty"`
	// Method 是请求方法。
	Method string `json:"method"`
	// PathPrefix 是普通记录的路径前缀。
	PathPrefix string `json:"pathPrefix"`
	// HotPrefix 与 HotEvery 用来让一小部分记录的 URL 含 Checkpoint5SearchHotNeedle：
	// 第 index 条记录在 index%HotEvery==0 时使用 HotPrefix，否则使用 PathPrefix。
	HotPrefix string `json:"hotPrefix,omitempty"`
	// HotEvery 是热记录间隔；0 表示没有热记录。
	HotEvery int `json:"hotEvery,omitempty"`
	// Concurrency 是并发写入数；0 表示 8。
	Concurrency int `json:"concurrency,omitempty"`
}

// SearchCaseSpec 是一个 `traffic search` 测量用例。
type SearchCaseSpec struct {
	// Label 是场景内稳定标签。
	Label string `json:"label"`
	// Filter 是过滤表达式（harness 自己生成）。
	Filter string `json:"filter"`
	// Limit 是 --limit。
	Limit int `json:"limit"`
	// ExpectPushdown 表示这条过滤式应当能下推 URL 条件；false 表示必须不下推。
	ExpectPushdown bool `json:"expectPushdown"`
	// AllowTimeout 表示本次测量预期可能触发 FILTER_EVALUATION_TIMEOUT；出现时只记录，不算场景失败。
	AllowTimeout bool `json:"allowTimeout"`
}

// DetailCaseSpec 是一个 `traffic detail` 测量用例。
//
// 记录由 harness 按 `Path` 与 `BodyBytes` 单独灌入（detail 场景只有两三条记录），因此不需要
// SeedSpec。
type DetailCaseSpec struct {
	// Label 是场景内稳定标签（small/large）。
	Label string `json:"label"`
	// Path 是精确 URL 路径；harness 用它从 search 结果里找回 trafficId。
	Path string `json:"path"`
	// BodyBytes 是请求正文大小。
	BodyBytes int `json:"bodyBytes"`
}

// Method 返回 detail 用例的请求方法：正文非空时用 POST，否则用 GET。
//
// 放在这里而不是编排文件：它是场景定义的纯函数，离线单测（`make check`）要能直接覆盖。
func (d DetailCaseSpec) Method() string {
	if d.BodyBytes > 0 {
		return "POST"
	}
	return "GET"
}

// SoakSpec 是 soak 场景的配置。
type SoakSpec struct {
	// Duration 是 soak 总时长。
	Duration time.Duration `json:"-"`
	// Cycle 是每一轮 wait 的间隔（启动 → 交付 → 取消 → 下一轮）。
	Cycle time.Duration `json:"-"`
	// SampleInterval 是资源采样（RSS/FD/goroutine）间隔。
	SampleInterval time.Duration `json:"-"`
	// FilterPrefix 是每轮 wait 的 URL 过滤前缀；实际过滤式会追加一次性 token。
	FilterPrefix string `json:"filterPrefix"`
	// Noise 是 soak 期间的背景流量。
	Noise NoiseSpec `json:"noise"`
}

// Checkpoint5Scenario 是一个检查点 5 性能场景的静态定义。
//
// 一个场景只覆盖一种测量：背景负载、search、body 正则、detail 或 soak。这样每个场景的 Session 都是
// 新建立的，缓存与 GC 状态不会跨场景串味（与检查点 4 同一原则）。
type Checkpoint5Scenario struct {
	// ID 是稳定标识。
	ID string `json:"id"`
	// Title 是简短标题。
	Title string `json:"title"`
	// Description 是配置说明。
	Description string `json:"description"`
	// Expected 是本场景要观察的行为。
	Expected string `json:"expected"`
	// RequestCacheSize 是 Session 的 --req-cache-size。
	RequestCacheSize int `json:"requestCacheSize"`
	// Noise 是背景噪声；nil 表示没有噪声。
	Noise *NoiseSpec `json:"-"`
	// Seed 是灌缓存配置；Records=0 表示本场景不灌数据。
	Seed SeedSpec `json:"seed"`
	// Searches 是 search 测量用例。
	Searches []SearchCaseSpec `json:"searches,omitempty"`
	// Details 是 detail 测量用例（同时决定灌入哪些记录）。
	Details []DetailCaseSpec `json:"details,omitempty"`
	// Soak 是 soak 配置；nil 表示不是 soak 场景。
	Soak *SoakSpec `json:"soak,omitempty"`
}

// DefaultCheckpoint5Scenarios 返回检查点 5 的六个场景（顺序固定）。
//
// 场景之间不共享 Session。`background-only` 的噪声速率、方法、路径前缀与检查点 4 的
// `url-pushdown` 完全一致（20 req/s GET，同一 fixture），这样两份报告的同机数值可以相减，拆出
// wait 自身占用的 Whistle CPU。
func DefaultCheckpoint5Scenarios() []Checkpoint5Scenario {
	return []Checkpoint5Scenario{
		{
			ID:    Scenario5BackgroundOnly,
			Title: "background traffic without any wait",
			Description: "Session with the default reqCacheSize, 20 requests/s of noise and no traffic wait; " +
				"same rate, method and path prefix as checkpoint 4's url-pushdown scenario.",
			Expected:         "Whistle CPU for background traffic alone; subtracting it from checkpoint 4's url-pushdown isolates the cost of one wait.",
			RequestCacheSize: 3000,
			Noise:            &NoiseSpec{Method: "GET", RatePerSecond: 20, Status: 200, PathPrefix: "/bench/noise/url"},
		},
		{
			ID:    Scenario5Search3000,
			Title: "search latency with a 3000-record cache",
			Description: "Session with --req-cache-size 3000 filled with 3000 records (every 500th URL carries the " +
				"pushable needle), then traffic search with a pushable URL filter and a non-pushable method filter.",
			Expected: "A pushable filter scans only the matching candidates; a method-only filter evaluates every record " +
				"in the cache. Both report readBytes and scannedCount from the summary.",
			RequestCacheSize: 3000,
			Seed: SeedSpec{
				Records: 3000, BodyBytes: 256, Method: "GET",
				PathPrefix: "/bench/seed/search/plain", HotPrefix: "/bench/seed/hot", HotEvery: 500,
			},
			Searches: []SearchCaseSpec{
				{Label: "url-pushdown", Filter: Checkpoint5SearchHotNeedle, Limit: 20, ExpectPushdown: true},
				{Label: "no-pushdown", Filter: "m:POST", Limit: 20},
			},
		},
		{
			ID:          Scenario5Search10000,
			Title:       "search latency with a 10000-record cache",
			Description: "Same as search-cache-3000 but with --req-cache-size 10000 and 10000 records.",
			Expected: "Compare against search-cache-3000: the cost of a full-cache scan at the largest supported " +
				"reqCacheSize (10000 is session.MaxRequestCacheSize).",
			RequestCacheSize: 10000,
			Seed: SeedSpec{
				Records: 10000, BodyBytes: 256, Method: "GET",
				PathPrefix: "/bench/seed/search/plain", HotPrefix: "/bench/seed/hot", HotEvery: 500,
			},
			Searches: []SearchCaseSpec{
				{Label: "url-pushdown", Filter: Checkpoint5SearchHotNeedle, Limit: 20, ExpectPushdown: true},
				{Label: "no-pushdown", Filter: "m:POST", Limit: 20},
			},
		},
		{
			ID:    Scenario5BodyRegex,
			Title: "body regex near the evaluation budget",
			Description: "Session filled with records whose request body is just below Whistle's 1 MiB request-body retention limit; " +
				"search runs a body regex that has to scan every body, plus a substring control with the same I/O.",
			Expected: "Records whether FILTER_EVALUATION_TIMEOUT is reached and how much I/O the scan does; the substring " +
				"control separates I/O cost from regex evaluation cost.",
			// session new 只接受 600–10000；取下限，500 条低于它，不会触发清理。
			RequestCacheSize: 600,
			// Whistle 2.10.9 默认只保留 1 MiB 以内的请求正文，超过整段丢弃为 body:false
			// （contracts/whistle-2.10.9-get-data.md §10）；正文必须低于这个上限，正则才有内容可扫。
			Seed: SeedSpec{
				Records: 500, BodyBytes: 1024*1024 - 1024, BodyMarker: Checkpoint5BodyMarker,
				Method: "POST", PathPrefix: "/bench/seed/large",
			},
			Searches: []SearchCaseSpec{
				{Label: "body-regex-scan", Filter: "reqB:/" + Checkpoint5BodyMarker + "[0-9]{8}/", Limit: 5, AllowTimeout: true},
				{Label: "body-substring-control", Filter: "reqB:" + Checkpoint5BodyMarker, Limit: 5, AllowTimeout: true},
			},
		},
		{
			ID:    Scenario5Detail,
			Title: "detail latency for small and 1 MiB bodies",
			Description: "Session with one small-bodied record and one 1 MiB-bodied record; traffic detail reads each " +
				"record with the default projection (which still transfers both bodies).",
			Expected:         "End-to-end traffic detail latency for a small body versus a 1 MiB body.",
			RequestCacheSize: 3000,
			Details: []DetailCaseSpec{
				{Label: "small-body", Path: "/bench/seed/detail/small", BodyBytes: 1024},
				{Label: "large-body", Path: "/bench/seed/detail/large", BodyBytes: 1 << 20},
			},
		},
		{
			ID:    Scenario5Soak,
			Title: "30-minute wait start/deliver/SIGTERM soak",
			Description: "Every 10 s a traffic wait is started, one target is delivered, then the wait is cancelled with " +
				"SIGTERM, under 20 requests/s of background noise; every minute Whistle and w2x RSS/FDs plus the " +
				"observer's goroutines are sampled.",
			Expected: "No monotonic growth in Whistle or wait RSS/FDs/goroutines across the run; every cycle exits, is " +
				"reaped and removes its observer state file. Stability is reported, not gated.",
			RequestCacheSize: 3000,
			Soak: &SoakSpec{
				Duration:       30 * time.Minute,
				Cycle:          10 * time.Second,
				SampleInterval: time.Minute,
				FilterPrefix:   "bench/soak",
				Noise:          NoiseSpec{Method: "GET", RatePerSecond: 20, Status: 200, PathPrefix: "/bench/noise/soak"},
			},
		},
	}
}

// checkpoint5ScenarioByID 查找检查点 5 场景定义。
func checkpoint5ScenarioByID(id string) (Checkpoint5Scenario, bool) {
	for _, scenario := range DefaultCheckpoint5Scenarios() {
		if scenario.ID == id {
			return scenario, true
		}
	}
	return Checkpoint5Scenario{}, false
}

// SelectCheckpoint5Scenarios 按筛选返回场景（保持默认顺序）。
func SelectCheckpoint5Scenarios(ids []string) []Checkpoint5Scenario {
	all := DefaultCheckpoint5Scenarios()
	if len(ids) == 0 {
		return all
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	selected := make([]Checkpoint5Scenario, 0, len(ids))
	for _, scenario := range all {
		if _, ok := wanted[scenario.ID]; ok {
			selected = append(selected, scenario)
		}
	}
	return selected
}

// 冒烟模式的规模上限。
//
// 冒烟只验证 harness 自身（Session 建立、灌数据、命令调用、采样、收尾），不代表任何数值。缓存规模
// 缩到 300 条仍能覆盖“下推只返回少量候选 / 不下推求值全部记录”这两条路径。
const (
	checkpoint5SmokeSeedRecords  = 300
	checkpoint5SmokeBodyRecords  = 4
	checkpoint5SmokeSoakDuration = time.Minute
	checkpoint5SmokeSoakCycle    = 5 * time.Second
	checkpoint5SmokeSoakSample   = 15 * time.Second
)

// BuildCheckpoint5Plan 把静态场景展开成本次运行的具体规模。
//
// 覆盖顺序固定：命令行/env 覆盖（Records、BodyRegexBytes、LargeBodyBytes、Soak 时长/周期/采样间隔）
// 优先，冒烟缩放只在没有显式覆盖时生效。这样 `-smoke` 一定能跑完，而显式值与报告 parameters
// 完全一致。
func BuildCheckpoint5Plan(scenario Checkpoint5Scenario, options Checkpoint5Options) Checkpoint5Scenario {
	plan := scenario
	plan.Seed = scenario.Seed
	plan.Searches = append([]SearchCaseSpec(nil), scenario.Searches...)
	plan.Details = append([]DetailCaseSpec(nil), scenario.Details...)
	if scenario.Noise != nil {
		noise := *scenario.Noise
		plan.Noise = &noise
	}
	if scenario.Soak != nil {
		soak := *scenario.Soak
		plan.Soak = &soak
	}

	if options.Records > 0 && plan.Seed.Records > 0 {
		plan.Seed.Records = options.Records
	}
	if scenario.ID == Scenario5BodyRegex {
		if options.BodyRegexBytes > 0 {
			plan.Seed.BodyBytes = options.BodyRegexBytes
		}
		if options.Records > 0 {
			plan.Seed.Records = options.Records
		}
	}
	if scenario.ID == Scenario5Detail && options.LargeBodyBytes > 0 {
		for index := range plan.Details {
			if plan.Details[index].Label == "large-body" {
				plan.Details[index].BodyBytes = options.LargeBodyBytes
			}
		}
	}
	if plan.Soak != nil {
		if options.SoakDuration > 0 {
			plan.Soak.Duration = options.SoakDuration
		}
		if options.SoakCycle > 0 {
			plan.Soak.Cycle = options.SoakCycle
		}
		if options.SoakSampleInterval > 0 {
			plan.Soak.SampleInterval = options.SoakSampleInterval
		}
	}
	if options.Smoke {
		switch scenario.ID {
		case Scenario5Search3000, Scenario5Search10000:
			if options.Records == 0 {
				plan.Seed.Records = checkpoint5SmokeSeedRecords
				// 热记录按比例放大间隔，保证 300 条里仍有少量可下推命中。
				plan.Seed.HotEvery = 50
			}
		case Scenario5BodyRegex:
			if options.Records == 0 {
				plan.Seed.Records = checkpoint5SmokeBodyRecords
			}
		}
	}
	return plan
}

// Checkpoint5SeedPath 返回第 index 条灌入记录的 URL 路径。
//
// 热记录（index%HotEvery==0）使用 HotPrefix，让“能下推”的用例只命中一小部分；其余用 PathPrefix。
// 它是纯函数，离线单测直接覆盖路径分配，避免“下推用例其实命中了全部记录”这种标签错误。
func Checkpoint5SeedPath(spec SeedSpec, index int) string {
	if spec.HotEvery > 0 && spec.HotPrefix != "" && index%spec.HotEvery == 0 {
		return fmt.Sprintf("%s/%d", spec.HotPrefix, index)
	}
	return fmt.Sprintf("%s/%d", spec.PathPrefix, index)
}

// Checkpoint5ExpectedSearches 返回场景里应当出现的 search 用例数。
//
// 编排层用它校验“计划里的用例都真的跑过”，避免计划与执行漂移后报告悄悄少一行。
func Checkpoint5ExpectedSearches(scenario Checkpoint5Scenario) int { return len(scenario.Searches) }

// Checkpoint5SeedCount 返回本场景计划写入的记录数（detail 场景按用例计算）。
func Checkpoint5SeedCount(scenario Checkpoint5Scenario) int {
	if len(scenario.Details) > 0 && scenario.Seed.Records == 0 {
		return len(scenario.Details)
	}
	return scenario.Seed.Records
}
