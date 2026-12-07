package checkpoint4

// 本文件是采集正确性 harness 的输入参数、场景清单与默认规模。
//
// 与检查点 4/5 的性能参数分开：正确性 harness 的规模轴是“每种并发发多少条、清理场景发多少条、
// 背景噪声多快、wait 等多久”，没有性能测量窗口。共用默认值（binary/whistle 包/日志/超时/隔离
// 根目录）仍走 `Options.baseDefaults`，避免三个入口对同一批参数给出不同默认值。

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// 采集正确性场景 ID（稳定标识，报告与 -scenarios 都用它）。
const (
	// ScenarioCorrectnessSearch 是大缓存下多种并发量的 search 完整性与保真度。
	ScenarioCorrectnessSearch = "search-fidelity"
	// ScenarioCorrectnessCleanup 是 reqCacheSize 溢出后的清理连续性与 coverage。
	ScenarioCorrectnessCleanup = "cache-cleanup"
	// ScenarioCorrectnessWait 是背景流量中多个 wait 的不漏不误。
	ScenarioCorrectnessWait = "wait-accuracy"
	// ScenarioCorrectnessReplay 是每种形态的 detail 全量投影与 replay 抽样。
	ScenarioCorrectnessReplay = "detail-replay"
)

// CorrectnessScenario 是一个采集正确性场景的静态定义。
type CorrectnessScenario struct {
	// ID 是稳定标识。
	ID string
	// Title 是简短标题。
	Title string
	// Description 是配置说明。
	Description string
	// Expected 是本场景要证明的行为。
	Expected string
	// RequestCacheSize 是 `session new --req-cache-size`。
	RequestCacheSize int
}

// DefaultCorrectnessScenarios 返回四个场景（顺序固定）。
func DefaultCorrectnessScenarios() []CorrectnessScenario {
	return []CorrectnessScenario{
		{
			ID:    ScenarioCorrectnessSearch,
			Title: "search completeness and fidelity under 1/8/32 concurrency",
			Description: "A Session with --req-cache-size 10000 receives the full shape corpus plus hundreds of " +
				"bulk requests at each concurrency level; every request is located by its unique URL substring, " +
				"then traffic detail compares method, URL, status, headers, body sha256/length, state and completeness.",
			Expected: "Every sent request appears exactly once within the retained cache; detail fields match the " +
				"truth ledger byte for byte except contract-declared differences.",
			RequestCacheSize: 10000,
		},
		{
			ID:    ScenarioCorrectnessCleanup,
			Title: "cache cleanup is measured before Whistle's time ageing starts",
			Description: "A Session with --req-cache-size 600 receives more than 3x that many requests so Whistle's " +
				"forced truncation runs; the snapshot is taken right after that cleanup tick and before the 2-minute " +
				"endTime ageing window, enumerating every item of each 100-record bucket.",
			Expected: "The evicted records are the oldest prefix (retained 2N..total-reqCacheSize, newest bucket " +
				"intact), no evicted record appears in any query, and the search summary/coverage report the " +
				"retained count honestly. Missing items in the middle are allowed once endTime ageing runs.",
			RequestCacheSize: 600,
		},
		{
			ID:    ScenarioCorrectnessWait,
			Title: "traffic wait delivers each target once and nothing else",
			Description: "Three waits with different filters and counts run under continuous background noise; " +
				"requests matching the same batch prefix are sent before ready, then the targets are sent after ready.",
			Expected: "Each target is delivered exactly once with ledger-matching content; pre-ready requests and " +
				"noise requests are never delivered.",
			RequestCacheSize: 3000,
		},
		{
			ID:    ScenarioCorrectnessReplay,
			Title: "detail and replay agree with the fixture",
			Description: "One representative of every corpus shape is read with a full detail projection and compared " +
				"to the ledger; replayable requests are replayed and the fixture's second receipt is compared, while " +
				"non-replayable requests must be rejected without a new fixture receipt.",
			Expected: "Detail matches the ledger for every shape; replay preserves method/path/query/headers/body and " +
				"the response; rejected replays never reach the fixture.",
			RequestCacheSize: 3000,
		},
	}
}

// correctnessScenarioByID 查找场景。
func correctnessScenarioByID(id string) (CorrectnessScenario, bool) {
	for _, scenario := range DefaultCorrectnessScenarios() {
		if scenario.ID == id {
			return scenario, true
		}
	}
	return CorrectnessScenario{}, false
}

// SelectCorrectnessScenarios 按筛选返回场景（保持默认顺序）。
func SelectCorrectnessScenarios(ids []string) []CorrectnessScenario {
	all := DefaultCorrectnessScenarios()
	if len(ids) == 0 {
		return all
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	selected := make([]CorrectnessScenario, 0, len(ids))
	for _, scenario := range all {
		if _, ok := wanted[scenario.ID]; ok {
			selected = append(selected, scenario)
		}
	}
	return selected
}

// CorrectnessOptions 是一次采集正确性 harness 运行的输入。
type CorrectnessOptions struct {
	// Binary 是待测的 w2x 二进制。
	Binary string
	// WhistlePackage 是要复制并插桩的 Whistle 2.10.9 包目录。
	WhistlePackage string
	// NodeBin 是 Node 可执行文件；空表示从 PATH 解析。
	NodeBin string
	// OutPath 与 MarkdownPath 是报告路径。
	OutPath      string
	MarkdownPath string
	// Root 是临时根目录；空表示 os.MkdirTemp。
	Root string
	// Scenarios 是场景筛选；空表示全部。
	Scenarios []string
	// Smoke 缩小规模（只验证 harness，不出结论）。
	Smoke bool
	// PlanOnly 只输出报告骨架，不启动任何进程。
	PlanOnly bool
	// KeepRoot 保留临时目录（失败时总是保留）。
	KeepRoot bool
	// NoiseScale 缩放背景噪声速率；0 表示 1.0。
	NoiseScale float64
	// Records 是每个并发档位发送的批量请求数。
	Records int
	// Concurrency 是并发档位（默认 1/8/32）。
	Concurrency []int
	// CleanupRecords 是清理场景发送的请求数。
	CleanupRecords int
	// NoiseRate 是 wait 场景的背景噪声速率（请求/秒）。
	NoiseRate float64
	// WaitTimeout 是 wait 的 --timeout。
	WaitTimeout time.Duration
	// ReadyTimeout 是等待 ready 帧的上限。
	ReadyTimeout time.Duration
	// CleanupTimeout 是等待“强制截断已发生且整批计数稳定”的上限。
	//
	// 实际的等待还会被 sendStarted+CACHE_TIME（按 endTime 老化的最早时刻）截短：过了那个时刻再等，
	// 只会等到老化把计数变小的结果，掩盖“强制截断没发生”。
	CleanupTimeout time.Duration
	// SearchLimit 是批量 search 的 --limit（最大 500）。
	SearchLimit int
	// CommandTimeout 是单次 traffic 命令的上限。
	CommandTimeout time.Duration
	// KillTimeout 是 `session kill` 的上限。
	KillTimeout time.Duration
	// LogWriter 是进度输出。
	LogWriter io.Writer
	// Today 只用于生成默认报告文件名。
	Today time.Time
}

// 采集正确性 harness 的规模默认值。
const (
	// DefaultCorrectnessRecords 是每个并发档位的批量请求数（完整运行）。
	DefaultCorrectnessRecords = 400
	// DefaultCorrectnessCleanupRecords 是清理场景的请求数。
	//
	// Whistle 只有在 len >= 3*reqCacheSize 时才强制截断（契约 §11）；reqCacheSize=600 时门槛是
	// 1800，所以完整运行与冒烟都不能低于它，否则场景证明不了清理发生过。
	DefaultCorrectnessCleanupRecords = 2000
	// correctnessSmokeCleanupRecords 是冒烟模式的最小清理规模（刚好跨过 3x 门槛）。
	correctnessSmokeCleanupRecords = 1800
	// DefaultCorrectnessNoiseRate 是 wait 场景的背景噪声速率。
	DefaultCorrectnessNoiseRate = 50
	// DefaultCorrectnessWaitTimeout 是 wait 的默认超时。
	DefaultCorrectnessWaitTimeout = 60 * time.Second
	// DefaultCorrectnessCleanupTimeout 是等待清理生效的上限。
	DefaultCorrectnessCleanupTimeout = 120 * time.Second
	// DefaultCorrectnessSearchLimit 是批量 search 的 --limit。
	DefaultCorrectnessSearchLimit = 500
	// DefaultCorrectnessCommandTimeout 是单次 traffic 命令的上限。
	DefaultCorrectnessCommandTimeout = 120 * time.Second
	// correctnessSmokeRecords 是冒烟模式的批量请求数。
	correctnessSmokeRecords = 12
	// correctnessSmokeNoiseRate 是冒烟模式的噪声速率。
	correctnessSmokeNoiseRate = 10
)

// correctnessDefaultConcurrency 是完整运行的并发档位。
func correctnessDefaultConcurrency() []int { return []int{1, 8, 32} }

// correctnessSmokeConcurrency 是冒烟模式的并发档位（去掉 32，保留两种路径）。
func correctnessSmokeConcurrency() []int { return []int{1, 8} }

// withCorrectnessDefaults 补齐零值并校验必填项。
func (o CorrectnessOptions) withCorrectnessDefaults() (CorrectnessOptions, error) {
	base, err := (Options{
		Smoke:        o.Smoke,
		ReadyTimeout: o.ReadyTimeout,
		KillTimeout:  o.KillTimeout,
		NoiseScale:   o.NoiseScale,
		LogWriter:    nil,
		Today:        o.Today,
	}).baseDefaults()
	if err != nil {
		return CorrectnessOptions{}, err
	}
	o.ReadyTimeout = base.ReadyTimeout
	o.KillTimeout = base.KillTimeout
	o.NoiseScale = base.NoiseScale
	o.Today = base.Today
	if o.LogWriter == nil {
		o.LogWriter = base.LogWriter
	}
	if o.Records <= 0 {
		o.Records = DefaultCorrectnessRecords
		if o.Smoke {
			o.Records = correctnessSmokeRecords
		}
	}
	if len(o.Concurrency) == 0 {
		if o.Smoke {
			o.Concurrency = correctnessSmokeConcurrency()
		} else {
			o.Concurrency = correctnessDefaultConcurrency()
		}
	}
	for _, value := range o.Concurrency {
		if value <= 0 || value > 64 {
			return CorrectnessOptions{}, fmt.Errorf("correctness: concurrency %d is outside 1..64", value)
		}
	}
	// search-fidelity 必须让全部账本记录留在 10000 条缓存里；超过缓存会让“per-ID 必须恰好一条”
	// 变成清理场景的问题，把产品正确性和容量假设混在一起。
	searchCacheSize := correctnessCacheSize(ScenarioCorrectnessSearch)
	planned := o.Records*len(o.Concurrency) + len(correctnessAllShapes()) + 2*len(o.Concurrency)
	if planned > searchCacheSize {
		return CorrectnessOptions{}, fmt.Errorf(
			"correctness: records(%d) x concurrency(%d) + corpus exceeds the search cache size %d; "+
				"lower -records or -concurrency (eviction is covered by cache-cleanup)",
			o.Records, len(o.Concurrency), searchCacheSize)
	}
	if o.CleanupRecords <= 0 {
		o.CleanupRecords = DefaultCorrectnessCleanupRecords
		if o.Smoke {
			o.CleanupRecords = correctnessSmokeCleanupRecords
		}
	}
	// 清理场景必须跨过 Whistle 的 3×reqCacheSize 门槛，否则“清理没有发生”会被误当成产品差异。
	if o.CleanupRecords < 3*600 {
		return CorrectnessOptions{}, fmt.Errorf(
			"correctness: cleanup records %d is below Whistle's 3x reqCacheSize threshold (1800)", o.CleanupRecords)
	}
	if o.NoiseRate <= 0 {
		o.NoiseRate = DefaultCorrectnessNoiseRate
		if o.Smoke {
			o.NoiseRate = correctnessSmokeNoiseRate
		}
	}
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = DefaultCorrectnessWaitTimeout
		if o.Smoke {
			o.WaitTimeout = 20 * time.Second
		}
	}
	if o.CleanupTimeout <= 0 {
		o.CleanupTimeout = DefaultCorrectnessCleanupTimeout
		if o.Smoke {
			o.CleanupTimeout = 60 * time.Second
		}
	}
	if o.SearchLimit <= 0 {
		o.SearchLimit = DefaultCorrectnessSearchLimit
	}
	if o.SearchLimit > 500 {
		return CorrectnessOptions{}, errors.New("correctness: search limit must not exceed 500")
	}
	if o.CommandTimeout <= 0 {
		o.CommandTimeout = DefaultCorrectnessCommandTimeout
	}
	if !o.PlanOnly {
		if strings.TrimSpace(o.Binary) == "" {
			return CorrectnessOptions{}, errors.New("correctness: -binary is required")
		}
		if strings.TrimSpace(o.WhistlePackage) == "" {
			return CorrectnessOptions{}, errors.New(
				"correctness: -whistle-package is required (a local Whistle 2.10.9 package directory)")
		}
	}
	seen := make(map[string]struct{}, len(o.Scenarios))
	normalized := make([]string, 0, len(o.Scenarios))
	for _, id := range o.Scenarios {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		if _, known := correctnessScenarioByID(trimmed); !known {
			return CorrectnessOptions{}, fmt.Errorf("correctness: unknown scenario %q", trimmed)
		}
		if _, duplicate := seen[trimmed]; duplicate {
			continue
		}
		seen[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}
	o.Scenarios = normalized
	date := o.Today.UTC().Format("2006-01-02")
	switch {
	case o.PlanOnly:
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/correctness-pending.json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/correctness.md"
		}
	case o.Smoke:
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/correctness-smoke-" + date + ".json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/correctness-smoke.md"
		}
	default:
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/correctness-" + date + ".json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/correctness.md"
		}
	}
	return o, nil
}

// ApplyCorrectnessEnv 用环境变量覆盖参数。
//
// 共同参数复用检查点 4 的 `ApplyEnv`（binary/whistle-package/node/out/md/root/scenarios/smoke/
// keep-root/noise-scale/kill-timeout）；正确性自己的规模轴用 `W2X_BENCH_CORR_*`。无法解析的值直接
// 报错，不静默退回默认值。
func ApplyCorrectnessEnv(options CorrectnessOptions, lookup func(string) (string, bool)) (CorrectnessOptions, error) {
	if lookup == nil {
		return options, nil
	}
	base, err := ApplyEnv(Options{
		Binary:         options.Binary,
		WhistlePackage: options.WhistlePackage,
		NodeBin:        options.NodeBin,
		OutPath:        options.OutPath,
		MarkdownPath:   options.MarkdownPath,
		Root:           options.Root,
		Scenarios:      options.Scenarios,
		Smoke:          options.Smoke,
		KeepRoot:       options.KeepRoot,
		NoiseScale:     options.NoiseScale,
		ReadyTimeout:   options.ReadyTimeout,
		KillTimeout:    options.KillTimeout,
		LogWriter:      options.LogWriter,
		Today:          options.Today,
	}, lookup)
	if err != nil {
		return options, err
	}
	options.Binary = base.Binary
	options.WhistlePackage = base.WhistlePackage
	options.NodeBin = base.NodeBin
	options.OutPath = base.OutPath
	options.MarkdownPath = base.MarkdownPath
	options.Root = base.Root
	options.Scenarios = base.Scenarios
	options.Smoke = base.Smoke
	options.KeepRoot = base.KeepRoot
	options.NoiseScale = base.NoiseScale
	options.ReadyTimeout = base.ReadyTimeout
	options.KillTimeout = base.KillTimeout
	options.LogWriter = base.LogWriter

	read := func(key string) (string, bool) {
		value, ok := lookup(key)
		value = strings.TrimSpace(value)
		return value, ok && value != ""
	}
	if value, ok := read("W2X_BENCH_CORR_RECORDS"); ok {
		number, err := strconv.Atoi(value)
		if err != nil || number <= 0 {
			return options, errors.New("correctness: W2X_BENCH_CORR_RECORDS must be a positive integer")
		}
		options.Records = number
	}
	if value, ok := read("W2X_BENCH_CORR_CLEANUP_RECORDS"); ok {
		number, err := strconv.Atoi(value)
		if err != nil || number <= 0 {
			return options, errors.New("correctness: W2X_BENCH_CORR_CLEANUP_RECORDS must be a positive integer")
		}
		options.CleanupRecords = number
	}
	if value, ok := read("W2X_BENCH_CORR_CONCURRENCY"); ok {
		parts := strings.Split(value, ",")
		parsed := make([]int, 0, len(parts))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			number, err := strconv.Atoi(part)
			if err != nil || number <= 0 {
				return options, errors.New("correctness: W2X_BENCH_CORR_CONCURRENCY must be comma-separated positive integers")
			}
			parsed = append(parsed, number)
		}
		options.Concurrency = parsed
	}
	if value, ok := read("W2X_BENCH_CORR_NOISE_RATE"); ok {
		rate, err := strconv.ParseFloat(value, 64)
		if err != nil || rate <= 0 {
			return options, errors.New("correctness: W2X_BENCH_CORR_NOISE_RATE must be a positive number")
		}
		options.NoiseRate = rate
	}
	for key, target := range map[string]*time.Duration{
		"W2X_BENCH_CORR_WAIT_TIMEOUT":    &options.WaitTimeout,
		"W2X_BENCH_CORR_CLEANUP_TIMEOUT": &options.CleanupTimeout,
		"W2X_BENCH_CORR_COMMAND_TIMEOUT": &options.CommandTimeout,
	} {
		value, ok := read(key)
		if !ok {
			continue
		}
		duration, err := parseDurationEnv(value)
		if err != nil {
			return options, fmt.Errorf("correctness: %s: %w", key, err)
		}
		*target = duration
	}
	return options, nil
}

// ResolveCorrectnessOutputPaths 返回补齐后的报告路径（入口在运行前打印）。
func ResolveCorrectnessOutputPaths(options CorrectnessOptions) (string, string, error) {
	resolved, err := options.withCorrectnessDefaults()
	if err != nil {
		return "", "", err
	}
	return resolved.OutPath, resolved.MarkdownPath, nil
}

// correctnessParameters 把选项投影成报告参数。
func correctnessParameters(options CorrectnessOptions) CorrectnessParameters {
	return CorrectnessParameters{
		Records:             options.Records,
		Concurrency:         append([]int(nil), options.Concurrency...),
		CleanupRecords:      options.CleanupRecords,
		NoiseRatePerSecond:  options.NoiseRate * options.NoiseScale,
		WaitTimeoutMs:       options.WaitTimeout.Milliseconds(),
		ReadyTimeoutMs:      options.ReadyTimeout.Milliseconds(),
		CleanupTimeoutMs:    options.CleanupTimeout.Milliseconds(),
		SearchLimit:         options.SearchLimit,
		CommandTimeoutMs:    options.CommandTimeout.Milliseconds(),
		KillTimeoutMs:       options.KillTimeout.Milliseconds(),
		ScenarioFilter:      append([]string(nil), options.Scenarios...),
		Smoke:               options.Smoke,
		KeepRoot:            options.KeepRoot,
		NoiseScale:          options.NoiseScale,
		SearchCacheSize:     correctnessCacheSize(ScenarioCorrectnessSearch),
		CleanupCacheSize:    correctnessCacheSize(ScenarioCorrectnessCleanup),
		WaitCacheSize:       correctnessCacheSize(ScenarioCorrectnessWait),
		ReplayCacheSize:     correctnessCacheSize(ScenarioCorrectnessReplay),
		CorpusShapes:        CorrectnessCorpusShapes(),
		BulkShapes:          CorrectnessBulkShapes(),
		CleanupShapes:       CorrectnessCleanupShapes(),
		ReplayShapeSampling: correctnessReplayShapeSampling(),
	}
}

// correctnessCacheSize 返回场景的 reqCacheSize。
func correctnessCacheSize(id string) int {
	scenario, ok := correctnessScenarioByID(id)
	if !ok {
		return 0
	}
	return scenario.RequestCacheSize
}

// correctnessReplayShapeSampling 返回 replay 抽样使用的形状名（报告覆盖矩阵使用）。
func correctnessReplayShapeSampling() []string {
	return []string{
		string(shapeGetText),
		string(shapePostText),
		string(shapePut64KiB),
		string(shapeDeleteEmpty),
		string(shapeOptionsEmpty),
		string(shapePostBinary),
	}
}

// correctnessReplayRejectSampling 返回预期被拒绝的 replay 形状（报告覆盖矩阵使用）。
func correctnessReplayRejectSampling() []string {
	return []string{
		string(shapePostGzipRequest),
		string(shapePostOverLimit),
		string(shapeGetWithBody),
	}
}
