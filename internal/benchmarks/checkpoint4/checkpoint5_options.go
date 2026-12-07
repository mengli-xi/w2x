package checkpoint4

// 本文件是检查点 5 harness 的输入参数与默认值。
//
// 与检查点 4 的 `Options` 分开：两者的报告文件、场景集合和规模轴不同（search 次数、detail 次数、
// soak 时长/周期）。共用的“隔离环境 + 采样间隔 + 日志”默认值仍走 `Options.baseDefaults`，避免同一
// 批参数在两个入口给出不同默认值。

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Checkpoint5Options 是一次检查点 5 harness 运行的输入。
//
// 零值在 `withDefaults` 里补齐；`Binary` 与 `WhistlePackage` 没有默认值，必须显式给出，避免 harness
// 静默使用 PATH 上某个无法解释的安装。
type Checkpoint5Options struct {
	// Binary 是待测的 w2x 二进制路径。
	Binary string
	// WhistlePackage 是要复制并插桩的 Whistle 2.10.9 包目录。
	WhistlePackage string
	// NodeBin 是 Node 可执行文件路径；空表示从 PATH 解析。
	NodeBin string
	// OutPath 是报告 JSON 路径；空时按 plan/smoke/full 给出默认值。
	OutPath string
	// MarkdownPath 是报告 Markdown 路径；空时按 plan/smoke/full 给出默认值。
	MarkdownPath string
	// Root 是 harness 的临时根目录；空表示 os.MkdirTemp。
	Root string
	// Scenarios 是场景 ID 筛选；空表示全部。
	Scenarios []string
	// Smoke 表示缩短规模的冒烟模式（只验证 harness，不出性能结论）。
	Smoke bool
	// PlanOnly 只输出场景骨架，不启动任何进程。
	PlanOnly bool
	// KeepRoot 保留临时目录（失败时总是保留以便排查）。
	KeepRoot bool
	// NoiseScale 缩放背景噪声速率；0 表示 1.0。
	NoiseScale float64
	// SampleInterval 是进程表采样间隔；0 表示 1s。
	SampleInterval time.Duration
	// StatsInterval 是 `session stats` 采样间隔；0 表示 5s。
	StatsInterval time.Duration
	// ReadyTimeout 是等待 wait ready 帧的上限；0 表示 20s。
	ReadyTimeout time.Duration
	// KillTimeout 是 `session kill` 的上限；0 表示 90s。
	KillTimeout time.Duration
	// SearchRuns 是每个 search 用例重复次数；0 表示 5。
	SearchRuns int
	// DetailRuns 是每个 detail 用例重复次数；0 表示 5。
	DetailRuns int
	// SoakDuration 是 soak 总时长；0 表示 30m。
	SoakDuration time.Duration
	// SoakCycle 是 soak 每一轮的间隔；0 表示 10s。
	SoakCycle time.Duration
	// SoakSampleInterval 是 soak 的资源采样间隔；0 表示 1m。
	SoakSampleInterval time.Duration
	// LargeBodyBytes 是 detail 场景“大正文”的字节数；0 表示 1 MiB。
	LargeBodyBytes int
	// BodyRegexBytes 是 body 正则场景每条正文的字节数；0 表示 1 MiB − 1 KiB。
	BodyRegexBytes int
	// Records 覆盖各场景灌入的记录数（0 表示按场景定义/冒烟缩放）。
	Records int
	// Checkpoint4ReportPath 是检查点 4 的 JSON 报告路径；用于生成“wait 自身份额”对照。
	// 空表示不生成对照，报告里写明缺少该文件。
	Checkpoint4ReportPath string
	// LogWriter 是进度与诊断输出；空表示 os.Stderr。
	LogWriter io.Writer
	// Today 只用于生成默认报告文件名；零值使用当前时间。
	Today time.Time
}

// 检查点 5 的规模默认值。
const (
	// DefaultCheckpoint5SearchRuns 是每个 search 用例的默认重复次数。
	DefaultCheckpoint5SearchRuns = 5
	// DefaultCheckpoint5DetailRuns 是每个 detail 用例的默认重复次数。
	DefaultCheckpoint5DetailRuns = 5
	// DefaultCheckpoint5SoakDuration 是 soak 默认时长（ADR 0020 R43：30 分钟）。
	DefaultCheckpoint5SoakDuration = 30 * time.Minute
	// DefaultCheckpoint5SoakCycle 是 soak 默认轮间隔。
	DefaultCheckpoint5SoakCycle = 10 * time.Second
	// DefaultCheckpoint5SoakSampleInterval 是 soak 默认资源采样间隔。
	DefaultCheckpoint5SoakSampleInterval = time.Minute
	// DefaultCheckpoint5LargeBodyBytes 是 detail 场景大正文的默认大小。
	DefaultCheckpoint5LargeBodyBytes = 1 << 20
	// DefaultCheckpoint5BodyRegexBytes 是 body 正则场景的默认正文大小：Whistle 2.10.9 默认只保留
	// 1 MiB 以内的请求正文（contracts/whistle-2.10.9-get-data.md §10），取 1 MiB 减 1 KiB；超过上限
	// 的正文整段丢弃为 body:false，正则就没有内容可扫。
	DefaultCheckpoint5BodyRegexBytes = 1024*1024 - 1024
)

// withDefaults 补齐零值并校验必填项。
//
// 共用默认值（采样间隔、超时、日志、噪声缩放）通过 `Options.baseDefaults` 补齐：两个检查点对同一
// 批参数必须给出相同默认值。检查点 5 不使用 `Options.Duration`（它是检查点 4 的场景窗口），冒烟
// 规模由 `BuildCheckpoint5Plan` 按场景缩放。
func (o Checkpoint5Options) withDefaults() (Checkpoint5Options, error) {
	base, err := (Options{
		Smoke:          o.Smoke,
		SampleInterval: o.SampleInterval,
		StatsInterval:  o.StatsInterval,
		ReadyTimeout:   o.ReadyTimeout,
		KillTimeout:    o.KillTimeout,
		NoiseScale:     o.NoiseScale,
		LogWriter:      o.LogWriter,
		Today:          o.Today,
	}).baseDefaults()
	if err != nil {
		return Checkpoint5Options{}, err
	}
	o.SampleInterval = base.SampleInterval
	o.StatsInterval = base.StatsInterval
	o.ReadyTimeout = base.ReadyTimeout
	o.KillTimeout = base.KillTimeout
	o.NoiseScale = base.NoiseScale
	o.LogWriter = base.LogWriter
	o.Today = base.Today

	if o.SearchRuns <= 0 {
		o.SearchRuns = DefaultCheckpoint5SearchRuns
	}
	if o.DetailRuns <= 0 {
		o.DetailRuns = DefaultCheckpoint5DetailRuns
	}
	// 冒烟规模在补齐阶段就落地：`BuildCheckpoint5Plan` 无法区分“用户显式写了 30m”与“用了默认
	// 30m”，只有这里补齐才能让显式覆盖优先、且报告 parameters 与实际规模一致。
	switch {
	case o.SoakDuration > 0:
	case o.Smoke:
		o.SoakDuration = checkpoint5SmokeSoakDuration
	default:
		o.SoakDuration = DefaultCheckpoint5SoakDuration
	}
	switch {
	case o.SoakCycle > 0:
	case o.Smoke:
		o.SoakCycle = checkpoint5SmokeSoakCycle
	default:
		o.SoakCycle = DefaultCheckpoint5SoakCycle
	}
	switch {
	case o.SoakSampleInterval > 0:
	case o.Smoke:
		o.SoakSampleInterval = checkpoint5SmokeSoakSample
	default:
		o.SoakSampleInterval = DefaultCheckpoint5SoakSampleInterval
	}
	if o.LargeBodyBytes <= 0 {
		o.LargeBodyBytes = DefaultCheckpoint5LargeBodyBytes
	}
	if o.BodyRegexBytes <= 0 {
		o.BodyRegexBytes = DefaultCheckpoint5BodyRegexBytes
	}
	if o.Records < 0 {
		return Checkpoint5Options{}, errors.New("checkpoint5: records must not be negative")
	}
	if !o.PlanOnly {
		if strings.TrimSpace(o.Binary) == "" {
			return Checkpoint5Options{}, errors.New("checkpoint5: -binary is required")
		}
		if strings.TrimSpace(o.WhistlePackage) == "" {
			return Checkpoint5Options{}, errors.New(
				"checkpoint5: -whistle-package is required (a local Whistle 2.10.9 package directory)")
		}
		if strings.TrimSpace(o.Checkpoint4ReportPath) != "" {
			absolute, err := absoluteExistingPath(o.Checkpoint4ReportPath)
			if err != nil {
				return Checkpoint5Options{}, fmt.Errorf("checkpoint5: -checkpoint4: %w", err)
			}
			o.Checkpoint4ReportPath = absolute
		}
	}
	seen := make(map[string]struct{}, len(o.Scenarios))
	normalized := make([]string, 0, len(o.Scenarios))
	for _, id := range o.Scenarios {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		if _, known := checkpoint5ScenarioByID(trimmed); !known {
			return Checkpoint5Options{}, fmt.Errorf("checkpoint5: unknown scenario %q", trimmed)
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
		// 模板不能覆盖正式报告：默认写到 pending 文件，Markdown 模板则可以更新。
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/checkpoint5-pending.json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/checkpoint5.md"
		}
	case o.Smoke:
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/checkpoint5-smoke-" + date + ".json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/checkpoint5-smoke.md"
		}
	default:
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/checkpoint5-" + date + ".json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/checkpoint5.md"
		}
	}
	return o, nil
}

// runnerOptions 把检查点 5 参数映射成共享编排需要的 `Options`。
//
// 只填隔离环境、采样、超时与日志相关的字段；`Duration`/`Smoke` 的场景窗口语义不在这里使用，冒烟
// 缩放由 `BuildCheckpoint5Plan` 负责。
func (o Checkpoint5Options) runnerOptions() Options {
	return Options{
		Binary:         o.Binary,
		WhistlePackage: o.WhistlePackage,
		NodeBin:        o.NodeBin,
		Root:           o.Root,
		Smoke:          o.Smoke,
		KeepRoot:       o.KeepRoot,
		NoiseScale:     o.NoiseScale,
		SampleInterval: o.SampleInterval,
		StatsInterval:  o.StatsInterval,
		ReadyTimeout:   o.ReadyTimeout,
		KillTimeout:    o.KillTimeout,
		LogWriter:      o.LogWriter,
		Today:          o.Today,
	}
}

// ApplyCheckpoint5Env 用环境变量覆盖检查点 5 参数。
//
// 共用的 `W2X_BENCH_*`（binary/whistle-package/node/out/md/root/scenarios/smoke/keep-root/
// sample-interval/stats-interval/noise-scale）复用检查点 4 的解析：两边对同一个变量名的解释必须
// 一致。`W2X_BENCH_DURATION` 在检查点 5 里表示“缩短最长的阶段（soak）”，因为它没有统一的场景窗口。
// 检查点 5 自己的规模轴用 `W2X_BENCH_C5_*`；无法解析的值直接报错，不静默退回默认值。
func ApplyCheckpoint5Env(options Checkpoint5Options, lookup func(string) (string, bool)) (Checkpoint5Options, error) {
	if lookup == nil {
		return options, nil
	}
	base, err := ApplyEnv(options.runnerOptions(), lookup)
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
	options.SampleInterval = base.SampleInterval
	options.StatsInterval = base.StatsInterval
	if base.Duration > 0 {
		options.SoakDuration = base.Duration
	}

	read := func(key string) (string, bool) {
		value, ok := lookup(key)
		value = strings.TrimSpace(value)
		return value, ok && value != ""
	}
	if value, ok := read("W2X_BENCH_C5_SEARCH_RUNS"); ok {
		runs, err := strconv.Atoi(value)
		if err != nil || runs <= 0 {
			return options, errors.New("checkpoint5: W2X_BENCH_C5_SEARCH_RUNS must be a positive integer")
		}
		options.SearchRuns = runs
	}
	if value, ok := read("W2X_BENCH_C5_DETAIL_RUNS"); ok {
		runs, err := strconv.Atoi(value)
		if err != nil || runs <= 0 {
			return options, errors.New("checkpoint5: W2X_BENCH_C5_DETAIL_RUNS must be a positive integer")
		}
		options.DetailRuns = runs
	}
	for key, target := range map[string]*time.Duration{
		"W2X_BENCH_C5_SOAK_DURATION":        &options.SoakDuration,
		"W2X_BENCH_C5_SOAK_CYCLE":           &options.SoakCycle,
		"W2X_BENCH_C5_SOAK_SAMPLE_INTERVAL": &options.SoakSampleInterval,
	} {
		value, ok := read(key)
		if !ok {
			continue
		}
		duration, err := parseDurationEnv(value)
		if err != nil {
			return options, fmt.Errorf("checkpoint5: %s: %w", key, err)
		}
		*target = duration
	}
	for key, target := range map[string]*int{
		"W2X_BENCH_C5_LARGE_BODY_BYTES": &options.LargeBodyBytes,
		"W2X_BENCH_C5_BODY_REGEX_BYTES": &options.BodyRegexBytes,
		"W2X_BENCH_C5_RECORDS":          &options.Records,
	} {
		value, ok := read(key)
		if !ok {
			continue
		}
		number, err := strconv.Atoi(value)
		if err != nil || number <= 0 {
			return options, fmt.Errorf("checkpoint5: %s must be a positive integer", key)
		}
		*target = number
	}
	if value, ok := read("W2X_BENCH_C5_CHECKPOINT4"); ok {
		options.Checkpoint4ReportPath = value
	}
	return options, nil
}

// ResolveCheckpoint5OutputPaths 返回补齐后的报告路径，供入口在运行前打印。
func ResolveCheckpoint5OutputPaths(options Checkpoint5Options) (string, string, error) {
	resolved, err := options.withDefaults()
	if err != nil {
		return "", "", err
	}
	return resolved.OutPath, resolved.MarkdownPath, nil
}

// absoluteExistingPath 把路径转成绝对路径并确认文件存在。
//
// 对照用的检查点 4 报告必须在启动任何进程之前就确认可读：否则 30 分钟 soak 跑完才发现路径写错，
// 只能重跑。
func absoluteExistingPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, not a checkpoint4 JSON report", absolute)
	}
	return absolute, nil
}
