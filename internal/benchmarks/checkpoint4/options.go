package checkpoint4

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// Options 是一次 harness 运行的输入。
//
// 零值字段在 `withDefaults` 里补齐；`Binary` 与 `WhistlePackage` 没有默认值，必须由调用方显式给出，
// 避免 harness 静默使用 PATH 上某个无法解释的安装。环境变量覆盖见 `ApplyEnv`，命令行 flag 再覆盖
// 环境变量（两者都在入口层调用）。
type Options struct {
	// Binary 是待测的 w2x 二进制路径。
	Binary string
	// WhistlePackage 是要复制并插桩的 Whistle 2.10.9 包目录。
	WhistlePackage string
	// NodeBin 是 Node 可执行文件路径；空表示从 PATH 解析。
	NodeBin string
	// OutPath 是报告 JSON 路径；空表示 docs/notes/benchmarks/checkpoint4-<date>.json。
	OutPath string
	// MarkdownPath 是报告 Markdown 路径；空表示 docs/notes/benchmarks/checkpoint4.md。
	MarkdownPath string
	// Root 是 harness 的临时根目录；空表示 os.MkdirTemp。
	Root string
	// Duration 覆盖每个场景的测量时长；0 表示按场景定义（冒烟模式用 8s）。
	Duration time.Duration
	// Scenarios 是场景 ID 筛选；空表示全部。
	Scenarios []string
	// Smoke 表示缩短时长的冒烟模式。
	Smoke bool
	// PlanOnly 只输出场景骨架（报告 template），不启动任何进程。
	PlanOnly bool
	// KeepRoot 保留临时目录（失败时总是保留以便排查）。
	KeepRoot bool
	// NoiseScale 缩放噪声速率；0 表示 1.0。
	NoiseScale float64
	// SampleInterval 是进程表采样间隔；0 表示 1s。
	SampleInterval time.Duration
	// StatsInterval 是 `session stats` 采样间隔；0 表示 5s。
	StatsInterval time.Duration
	// ReadyTimeout 是等待 ready 帧的上限；0 表示 20s。
	ReadyTimeout time.Duration
	// KillTimeout 是 `session kill` 的上限；0 表示 90s。
	KillTimeout time.Duration
	// LogWriter 是进度与诊断输出；空表示 os.Stderr。
	LogWriter io.Writer
	// Today 只用于生成默认报告文件名；零值使用当前时间。
	Today time.Time
}

// SmokeDuration 是冒烟模式每个场景的默认时长。
const SmokeDuration = 8 * time.Second

// DefaultSampleInterval 是进程表默认采样间隔。
const DefaultSampleInterval = time.Second

// DefaultStatsInterval 是 `session stats` 默认采样间隔。
const DefaultStatsInterval = 5 * time.Second

// baseDefaults 补齐与检查点无关的通用参数。
//
// 检查点 4 与检查点 5 共用隔离环境、进程采样、`session stats` 采样与日志设置；把这段补齐逻辑抽出
// 来，避免两个入口对同一批默认值给出不同结果。报告路径的默认值与场景 ID 校验仍由各检查点自己做，
// 因为它们的报告文件名和场景集合不同。
func (o Options) baseDefaults() (Options, error) {
	if o.Smoke && o.Duration <= 0 {
		o.Duration = SmokeDuration
	}
	if o.SampleInterval <= 0 {
		o.SampleInterval = DefaultSampleInterval
	}
	if o.StatsInterval <= 0 {
		o.StatsInterval = DefaultStatsInterval
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = 20 * time.Second
	}
	if o.KillTimeout <= 0 {
		o.KillTimeout = 90 * time.Second
	}
	if o.NoiseScale == 0 {
		o.NoiseScale = 1
	}
	if o.NoiseScale < 0 {
		return Options{}, errors.New("checkpoint4: noise scale must not be negative")
	}
	if o.LogWriter == nil {
		o.LogWriter = os.Stderr
	}
	if o.Today.IsZero() {
		o.Today = time.Now()
	}
	return o, nil
}

// withDefaults 补齐零值并校验必填项。
//
// 不在 `Run` 的多个分支里各补一次：环境变量/flag 的覆盖结果必须与报告 `parameters` 完全一致。
func (o Options) withDefaults() (Options, error) {
	base, err := o.baseDefaults()
	if err != nil {
		return Options{}, err
	}
	o = base
	if !o.PlanOnly {
		if strings.TrimSpace(o.Binary) == "" {
			return Options{}, errors.New("checkpoint4: -binary is required")
		}
		if strings.TrimSpace(o.WhistlePackage) == "" {
			return Options{}, errors.New(
				"checkpoint4: -whistle-package is required (a local Whistle 2.10.9 package directory)")
		}
	}
	seen := make(map[string]struct{}, len(o.Scenarios))
	normalized := make([]string, 0, len(o.Scenarios))
	for _, id := range o.Scenarios {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		if _, known := scenarioByID(trimmed); !known {
			return Options{}, fmt.Errorf("checkpoint4: unknown scenario %q", trimmed)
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
			o.OutPath = "docs/notes/benchmarks/checkpoint4-pending.json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/checkpoint4.md"
		}
	case o.Smoke:
		// 冒烟结果不能覆盖正式报告；默认写到独立的 smoke 文件。
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/checkpoint4-smoke-" + date + ".json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/checkpoint4-smoke.md"
		}
	default:
		if o.OutPath == "" {
			o.OutPath = "docs/notes/benchmarks/checkpoint4-" + date + ".json"
		}
		if o.MarkdownPath == "" {
			o.MarkdownPath = "docs/notes/benchmarks/checkpoint4.md"
		}
	}
	return o, nil
}

// ApplyEnv 用环境变量覆盖 Options。
//
// 环境变量是“在宿主机上一条命令跑冒烟”的入口，只接受已经定义过的名字；无法解析的值直接报错，
// 不静默退回默认值——否则一次拼错会得到一份看起来正常、实际是完整时长的报告。
func ApplyEnv(options Options, lookup func(string) (string, bool)) (Options, error) {
	if lookup == nil {
		return options, nil
	}
	read := func(key string) (string, bool) {
		value, ok := lookup(key)
		return strings.TrimSpace(value), ok && strings.TrimSpace(value) != ""
	}
	if value, ok := read("W2X_BENCH_BINARY"); ok {
		options.Binary = value
	}
	if value, ok := read("W2X_BENCH_WHISTLE_PACKAGE"); ok {
		options.WhistlePackage = value
	}
	if value, ok := read("W2X_BENCH_NODE"); ok {
		options.NodeBin = value
	}
	if value, ok := read("W2X_BENCH_OUT"); ok {
		options.OutPath = value
	}
	if value, ok := read("W2X_BENCH_MD"); ok {
		options.MarkdownPath = value
	}
	if value, ok := read("W2X_BENCH_ROOT"); ok {
		options.Root = value
	}
	if value, ok := read("W2X_BENCH_DURATION"); ok {
		duration, err := parseDurationEnv(value)
		if err != nil {
			return options, fmt.Errorf("checkpoint4: W2X_BENCH_DURATION: %w", err)
		}
		options.Duration = duration
	}
	if value, ok := read("W2X_BENCH_SCENARIOS"); ok {
		parts := strings.Split(value, ",")
		options.Scenarios = options.Scenarios[:0]
		for _, part := range parts {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				options.Scenarios = append(options.Scenarios, trimmed)
			}
		}
	}
	if value, ok := read("W2X_BENCH_SMOKE"); ok {
		smoke, err := strconv.ParseBool(value)
		if err != nil {
			return options, fmt.Errorf("checkpoint4: W2X_BENCH_SMOKE: %w", err)
		}
		options.Smoke = smoke
	}
	if value, ok := read("W2X_BENCH_KEEP_ROOT"); ok {
		keep, err := strconv.ParseBool(value)
		if err != nil {
			return options, fmt.Errorf("checkpoint4: W2X_BENCH_KEEP_ROOT: %w", err)
		}
		options.KeepRoot = keep
	}
	if value, ok := read("W2X_BENCH_NOISE_SCALE"); ok {
		scale, err := strconv.ParseFloat(value, 64)
		if err != nil || scale < 0 {
			return options, fmt.Errorf("checkpoint4: W2X_BENCH_NOISE_SCALE must be a non-negative number")
		}
		options.NoiseScale = scale
	}
	if value, ok := read("W2X_BENCH_SAMPLE_INTERVAL"); ok {
		duration, err := parseDurationEnv(value)
		if err != nil {
			return options, fmt.Errorf("checkpoint4: W2X_BENCH_SAMPLE_INTERVAL: %w", err)
		}
		options.SampleInterval = duration
	}
	if value, ok := read("W2X_BENCH_STATS_INTERVAL"); ok {
		duration, err := parseDurationEnv(value)
		if err != nil {
			return options, fmt.Errorf("checkpoint4: W2X_BENCH_STATS_INTERVAL: %w", err)
		}
		options.StatsInterval = duration
	}
	return options, nil
}

// parseDurationEnv 接受 Go duration 或纯秒数。
//
// 纯秒数是给“只想快速缩短”的调用方准备的；两种写法都只产生一个明确时长，不做单位猜测。
func parseDurationEnv(value string) (time.Duration, error) {
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		if seconds <= 0 {
			return 0, errors.New("duration must be positive")
		}
		return time.Duration(seconds * float64(time.Second)), nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if duration <= 0 {
		return 0, errors.New("duration must be positive")
	}
	return duration, nil
}

// ResolveOutputPaths 返回默认补齐后的报告路径，供入口在运行前打印。
//
// 它复用同一份 withDefaults，避免入口自己再写一套 smoke/pending/full 的默认文件名。
func ResolveOutputPaths(options Options) (string, string, error) {
	resolved, err := options.withDefaults()
	if err != nil {
		return "", "", err
	}
	return resolved.OutPath, resolved.MarkdownPath, nil
}
