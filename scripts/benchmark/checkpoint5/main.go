//go:build benchmark

// Command checkpoint5 是检查点 5 性能 harness 的入口。
//
// 它不进入产品构建，也不被 `make check` 执行：真实编排需要 `/bin/ps`、真实 Whistle 2.10.9、本机端口
// 与 `lsof`。编排与可测试核心都在 `internal/benchmarks/checkpoint4` 的 `checkpoint5_*` 文件里；本入口
// 只合并默认值、环境变量与命令行 flag。
//
// 用法示例（详见 docs/notes/benchmarks/checkpoint5.md）：
//
//	go run -tags benchmark ./scripts/benchmark/checkpoint5 \
//	  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
//	  -checkpoint4 docs/notes/benchmarks/checkpoint4-2026-11-07.json \
//	  -out docs/notes/benchmarks/checkpoint5-2026-11-10.json \
//	  -md  docs/notes/benchmarks/checkpoint5.md
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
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
	outPath, markdownPath, pathErr := checkpoint4.ResolveCheckpoint5OutputPaths(options)
	if pathErr != nil {
		fmt.Fprintln(os.Stderr, "checkpoint5:", pathErr)
		os.Exit(2)
	}
	if err := checkpoint4.RunCheckpoint5(ctx, options); err != nil {
		fmt.Fprintln(os.Stderr, "checkpoint5:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "[checkpoint5] report: %s\n", outPath)
	fmt.Fprintf(os.Stderr, "[checkpoint5] markdown: %s\n", markdownPath)
}

// parseOptions 合并默认值、环境变量与命令行 flag。
//
// 顺序是 env < flag：环境变量用于“一条命令缩短冒烟”，显式 flag 用于正式运行覆盖。
func parseOptions(args []string, lookup func(string) (string, bool)) (checkpoint4.Checkpoint5Options, error) {
	options, err := checkpoint4.ApplyCheckpoint5Env(checkpoint4.Checkpoint5Options{}, lookup)
	if err != nil {
		return options, err
	}
	flags := flag.NewFlagSet("checkpoint5", flag.ContinueOnError)
	binary := flags.String("binary", options.Binary, "path to the built w2x binary")
	whistlePackage := flags.String("whistle-package", options.WhistlePackage,
		"local Whistle 2.10.9 package directory (copied and instrumented for the get-data counter)")
	node := flags.String("node", options.NodeBin, "path to the node executable (default: from PATH)")
	out := flags.String("out", options.OutPath, "report JSON path")
	md := flags.String("md", options.MarkdownPath, "report Markdown path")
	root := flags.String("root", options.Root, "temporary root (must be empty; default: os.MkdirTemp)")
	scenarios := flags.String("scenarios", strings.Join(options.Scenarios, ","), "comma-separated scenario IDs")
	smoke := flags.Bool("smoke", options.Smoke, "short smoke run (scaled-down phases)")
	plan := flags.Bool("plan", options.PlanOnly, "write the template report without starting any process")
	keep := flags.Bool("keep", options.KeepRoot, "keep the temporary root after a successful run")
	noiseScale := flags.Float64("noise-scale", options.NoiseScale, "scale background noise rates")
	sampleInterval := flags.Duration("sample-interval", options.SampleInterval, "process table sampling interval")
	statsInterval := flags.Duration("stats-interval", options.StatsInterval, "session stats sampling interval")
	searchRuns := flags.Int("search-runs", options.SearchRuns, "repetitions per traffic search case")
	detailRuns := flags.Int("detail-runs", options.DetailRuns, "repetitions per traffic detail case")
	soakDuration := flags.Duration("soak-duration", options.SoakDuration, "total soak duration")
	soakCycle := flags.Duration("soak-cycle", options.SoakCycle, "soak wait cycle interval")
	soakSample := flags.Duration("soak-sample-interval", options.SoakSampleInterval, "soak resource sampling interval")
	largeBody := flags.Int("large-body-bytes", options.LargeBodyBytes, "detail large-body size in bytes")
	bodyRegexBytes := flags.Int("body-regex-bytes", options.BodyRegexBytes,
		"per-record body size for the body-regex scenario (bytes)")
	records := flags.Int("records", options.Records, "override seeded record count (0 = per scenario)")
	checkpoint4Report := flags.String("checkpoint4", options.Checkpoint4ReportPath,
		"checkpoint 4 JSON report used for the wait-share comparison")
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
	options.SampleInterval = *sampleInterval
	options.StatsInterval = *statsInterval
	options.SearchRuns = *searchRuns
	options.DetailRuns = *detailRuns
	options.SoakDuration = *soakDuration
	options.SoakCycle = *soakCycle
	options.SoakSampleInterval = *soakSample
	options.LargeBodyBytes = *largeBody
	options.BodyRegexBytes = *bodyRegexBytes
	options.Records = *records
	options.Checkpoint4ReportPath = *checkpoint4Report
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
