package session

import (
	"context"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session/query"
)

// 本文件注册只读 `session stats`（ADR 0019 R32/R33）。
//
// 它是 unary 命令：只支持 JSON/text，NDJSON 由框架拒绝；不写 state、不获取 mutation 锁、不删除 gone
// 的观察者文件、不 probe 或修复 Whistle。

// statsDataVersion 是 `session.stats` 的输出形状版本。
//
// stats 是检查点 4 新命令，dataVersion 从 1 开始；它不复用 `SessionStatusItem`。
const statsDataVersion = 1

// StatsModule 返回 `session stats` 命令。
func StatsModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "stats"},
		Short: "Sample Whistle runtime cost and live traffic-wait observers",
		Descriptor: protocol.Descriptor{
			ID:          "session.stats",
			DataVersion: statsDataVersion,
		},
		DiagnosticSelector: diagnosticSelector,
		MaxItemBytes:       maxItemBytes,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.MaximumNArgs(1)
			cmd.Long = "Sample the runtime cost of one running session, read-only.\n\n" +
				"The command still runs /bin/ps for RSS, CPU and process-count sampling (including on darwin), twice, " +
				"1 s apart (the CPU window), and reports the Whistle pid, its process count including " +
				"pfork descendants, cumulative CPU, the CPU share used inside that window, and resident " +
				"memory. Because of that window the command takes about a second. If the recorded Whistle " +
				"main PID is not in the process table, it reports processCount 0 with null CPU/RSS and " +
				"attaches SESSION_WHISTLE_PID_NOT_FOUND without performing ownership proof.\n\n" +
				"Each ps sample times out after 2 s, sends SIGKILL and waits at most another 150 ms. " +
				"A stuck ps returns SESSION_STATS_UNAVAILABLE; it may remain until the kernel lets it exit. " +
				"Only this read-only sample abandons waiting, never Whistle start/stop.\n\n" +
				"It then lists the status files that running observation commands (for example `traffic wait`) " +
				"publish under <HOME>/.w2x/go-v1/runtime/observers/<session-uuid>/, each classified as " +
				"alive/gone/corrupt, plus totals over the alive ones. A stopped session returns " +
				"SESSION_NOT_RUNNING, a transitional or needs-recovery session returns SESSION_BUSY or " +
				"SESSION_NEEDS_RECOVERY. Nothing is written, locked or cleaned up: gone files stay until " +
				"`session kill` removes the runtime batch.\n\n" +
				"Without a positional selector the target comes from W2X_SESSION and then from the nearest " +
				"workspace attachment, exactly like `session status`."
			cmd.Example = "  w2x session stats\n" +
				"  w2x session stats ios-login\n" +
				"  w2x session stats --format text"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := resolveQuery(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				result, err := useCase.Stats(ctx, query.StatsInput{Session: positionalSession(args)})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     result.Data,
					Text:     query.RenderStats(result.Data, result.Warnings...),
					Warnings: result.Warnings,
				}, nil
			}}
		},
	}
}
