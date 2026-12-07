//go:build benchmark

// Command correctness 是采集正确性 harness 的入口。
//
// 它不进入产品构建，也不被 `make check` 执行：真实编排需要 `/bin/ps`、真实 Whistle 2.10.9 与本机
// 端口。编排、账本、比较器与报告在 `internal/benchmarks/checkpoint4` 的 `correctness_*` 文件里；
// 本入口只合并默认值、环境变量与命令行 flag。
//
// 用法示例（详见 docs/notes/benchmarks/correctness.md）：
//
//	go run -tags benchmark ./scripts/benchmark/correctness \
//	  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
//	  -out docs/notes/benchmarks/correctness-2026-11-10.json \
//	  -md  docs/notes/benchmarks/correctness.md
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"w2x/internal/benchmarks/checkpoint4"
)

func main() {
	options, err := parseOptions(os.Args[1:], os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	// Ctrl-C/SIGTERM 取消当前场景：wait 子进程收到 SIGTERM，Session 仍由 defer 里的 session kill 清理。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	outPath, markdownPath, pathErr := checkpoint4.ResolveCorrectnessOutputPaths(options)
	if pathErr != nil {
		fmt.Fprintln(os.Stderr, "correctness:", pathErr)
		os.Exit(2)
	}
	if err := checkpoint4.RunCorrectness(ctx, options); err != nil {
		fmt.Fprintln(os.Stderr, "correctness:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "[correctness] report: %s\n", outPath)
	fmt.Fprintf(os.Stderr, "[correctness] markdown: %s\n", markdownPath)
}

// parseOptions 合并默认值、环境变量与命令行 flag（顺序 env < flag）。
func parseOptions(args []string, lookup func(string) (string, bool)) (checkpoint4.CorrectnessOptions, error) {
	options, err := checkpoint4.ApplyCorrectnessEnv(checkpoint4.CorrectnessOptions{}, lookup)
	if err != nil {
		return options, err
	}
	flags := flag.NewFlagSet("correctness", flag.ContinueOnError)
	binary := flags.String("binary", options.Binary, "path to the built w2x binary")
	whistlePackage := flags.String("whistle-package", options.WhistlePackage,
		"local Whistle 2.10.9 package directory (copied, not modified)")
	node := flags.String("node", options.NodeBin, "path to the node executable (default: from PATH)")
	out := flags.String("out", options.OutPath, "report JSON path")
	md := flags.String("md", options.MarkdownPath, "report Markdown path")
	root := flags.String("root", options.Root, "temporary root (must be empty; default: os.MkdirTemp)")
	scenarios := flags.String("scenarios", strings.Join(options.Scenarios, ","), "comma-separated scenario IDs")
	smoke := flags.Bool("smoke", options.Smoke, "scaled-down smoke run")
	plan := flags.Bool("plan", options.PlanOnly, "write the template report without starting any process")
	keep := flags.Bool("keep", options.KeepRoot, "keep the temporary root after a successful run")
	noiseScale := flags.Float64("noise-scale", options.NoiseScale, "scale background noise rates")
	records := flags.Int("records", options.Records, "bulk requests per concurrency level")
	concurrency := flags.String("concurrency", joinInts(options.Concurrency), "comma-separated concurrency levels")
	cleanupRecords := flags.Int("cleanup-records", options.CleanupRecords,
		"requests for the cache-cleanup scenario (must be at least 3x reqCacheSize)")
	noiseRate := flags.Float64("noise-rate", options.NoiseRate, "background noise requests per second in wait-accuracy")
	waitTimeout := flags.Duration("wait-timeout", options.WaitTimeout, "traffic wait --timeout")
	readyTimeout := flags.Duration("ready-timeout", options.ReadyTimeout, "upper bound for the wait ready frame")
	cleanupTimeout := flags.Duration("cleanup-timeout", options.CleanupTimeout,
		"upper bound for observing Whistle's forced-truncation tick (the 2-minute endTime ageing window caps it)")
	commandTimeout := flags.Duration("command-timeout", options.CommandTimeout, "per traffic command timeout")
	killTimeout := flags.Duration("kill-timeout", options.KillTimeout, "session kill timeout")
	searchLimit := flags.Int("search-limit", options.SearchLimit, "traffic search --limit for batch checks")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	options.Binary = *binary
	options.WhistlePackage = *whistlePackage
	options.NodeBin = *node
	options.OutPath = *out
	options.MarkdownPath = *md
	options.Root = *root
	options.Smoke = *smoke
	options.PlanOnly = *plan
	options.KeepRoot = *keep
	options.NoiseScale = *noiseScale
	options.Records = *records
	options.CleanupRecords = *cleanupRecords
	options.NoiseRate = *noiseRate
	options.WaitTimeout = *waitTimeout
	options.ReadyTimeout = *readyTimeout
	options.CleanupTimeout = *cleanupTimeout
	options.CommandTimeout = *commandTimeout
	options.KillTimeout = *killTimeout
	options.SearchLimit = *searchLimit
	if strings.TrimSpace(*concurrency) != "" {
		parsed, err := parseInts(*concurrency)
		if err != nil {
			return options, fmt.Errorf("correctness: -concurrency: %w", err)
		}
		options.Concurrency = parsed
	}
	if strings.TrimSpace(*scenarios) != "" {
		parts := strings.Split(*scenarios, ",")
		options.Scenarios = options.Scenarios[:0]
		for _, part := range parts {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				options.Scenarios = append(options.Scenarios, trimmed)
			}
		}
	}
	return options, nil
}

// joinInts 把并发档位渲染成 flag 默认值。
func joinInts(values []int) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, strconv.Itoa(value))
	}
	return strings.Join(parts, ",")
}

// parseInts 解析逗号分隔正整数。
func parseInts(value string) ([]int, error) {
	parts := strings.Split(value, ",")
	parsed := make([]int, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		number, err := strconv.Atoi(part)
		if err != nil || number <= 0 {
			return nil, fmt.Errorf("%q is not a positive integer", part)
		}
		parsed = append(parsed, number)
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("no concurrency level was parsed")
	}
	return parsed, nil
}
