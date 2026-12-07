//go:build benchmark

// Command checkpoint4 是检查点 4 `traffic wait` 性能 harness 的入口。
//
// 它不进入产品构建，也不被 `make check` 执行：默认只编译 `cmd/...` 与 `internal/...`，这里只由
// 协调者在宿主机上显式运行。真实编排与可测试核心都在 `internal/benchmarks/checkpoint4`。
//
// 用法示例（详见 docs/notes/benchmarks/checkpoint4.md）：
//
//	go run -tags benchmark ./scripts/benchmark/checkpoint4 \
//	  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
//	  -out docs/notes/benchmarks/checkpoint4-2026-11-06.json \
//	  -md  docs/notes/benchmarks/checkpoint4.md
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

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
	outPath, markdownPath, pathErr := checkpoint4.ResolveOutputPaths(options)
	if pathErr != nil {
		fmt.Fprintln(os.Stderr, "checkpoint4:", pathErr)
		os.Exit(2)
	}
	if err := checkpoint4.Run(ctx, options); err != nil {
		fmt.Fprintln(os.Stderr, "checkpoint4:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "[checkpoint4] report: %s\n", outPath)
	fmt.Fprintf(os.Stderr, "[checkpoint4] markdown: %s\n", markdownPath)
}

// parseOptions 合并默认值、环境变量与命令行 flag。
//
// 顺序是 env < flag：环境变量用于“一条命令缩短冒烟”，显式 flag 用于正式运行覆盖。
func parseOptions(args []string, lookup func(string) (string, bool)) (checkpoint4.Options, error) {
	options, err := checkpoint4.ApplyEnv(checkpoint4.Options{}, lookup)
	if err != nil {
		return options, err
	}
	flags := flag.NewFlagSet("checkpoint4", flag.ContinueOnError)
	binary := flags.String("binary", options.Binary, "path to the built w2x binary")
	whistlePackage := flags.String("whistle-package", options.WhistlePackage,
		"local Whistle 2.10.9 package directory (copied and instrumented for the get-data counter)")
	node := flags.String("node", options.NodeBin, "path to the node executable (default: from PATH)")
	out := flags.String("out", options.OutPath, "report JSON path")
	md := flags.String("md", options.MarkdownPath, "report Markdown path")
	root := flags.String("root", options.Root, "temporary root (must be empty; default: os.MkdirTemp)")
	duration := flags.String("duration", durationFlag(options.Duration), "measurement duration per scenario (Go duration)")
	scenarios := flags.String("scenarios", strings.Join(options.Scenarios, ","), "comma-separated scenario IDs")
	smoke := flags.Bool("smoke", options.Smoke, "short smoke run (8s per scenario)")
	plan := flags.Bool("plan", options.PlanOnly, "write the template report without starting any process")
	keep := flags.Bool("keep", options.KeepRoot, "keep the temporary root after a successful run")
	noiseScale := flags.Float64("noise-scale", options.NoiseScale, "scale background noise rates")
	sampleInterval := flags.Duration("sample-interval", options.SampleInterval, "process table sampling interval")
	statsInterval := flags.Duration("stats-interval", options.StatsInterval, "session stats sampling interval")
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
	if strings.TrimSpace(*duration) != "" {
		parsed, err := time.ParseDuration(*duration)
		if err != nil || parsed <= 0 {
			return options, fmt.Errorf("checkpoint4: -duration must be a positive Go duration")
		}
		options.Duration = parsed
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

// durationFlag 渲染默认时长；零值表示按场景定义。
func durationFlag(value time.Duration) string {
	if value <= 0 {
		return ""
	}
	return value.String()
}
