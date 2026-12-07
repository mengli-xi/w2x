package session

import (
	"context"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session/query"
	"w2x/internal/session/status"
)

// 本文件注册两个只读查询 leaf：`session status` 与 `session list`。
//
// 两者都是纯读：不启动/停止/修复任何东西，不写 state，不获取 mutation 锁，也不 signal 进程。
// 输出形状由 internal/session/status 的同一个 `SessionStatusItem` 定义。

// StatusModule 返回 `session status` 命令。
//
// 它是 unary 命令：确认目标后总是返回 exit 0（即使 health 是 unreachable/timeout/drifted）；
// 只有目标不存在、state/schema 不可信或查询自身无法完成才返回错误。NDJSON 由框架拒绝。
func StatusModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"session", "status"},
		Short: "Show one managed session's durable state and live health",
		Descriptor: protocol.Descriptor{
			ID:          "session.status",
			DataVersion: dataVersion,
		},
		DiagnosticSelector: diagnosticSelector,
		MaxItemBytes:       maxItemBytes,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.MaximumNArgs(1)
			cmd.Long = "Show one managed session: durable lifecycle plus a bounded, read-only health probe.\n\n" +
				"Without a positional selector the target comes from W2X_SESSION and then from the nearest " +
				"workspace attachment; a malformed explicit target never falls back. A running session is probed " +
				"once, read-only: control API reachability, API pid/port/storage, identity nonce, runtime " +
				"capabilities and the current LAN addresses. Probe failures are reported as " +
				"unreachable/timeout/identity-mismatch/drifted in `data.health`; the command does not repair, " +
				"restart or rewrite anything, and still exits 0 because the query itself completed.\n\n" +
				"`durable.profiles`, when present, lists injected snapshot level/name/layer/path/digest in creation order; " +
				"profile files are not reread and these entries do not prove rules still remain active. " +
				"`session status --wait` is not registered yet." + identityRetryHelp
			cmd.Example = "  w2x session status\n" +
				"  w2x session status ios-login\n" +
				"  w2x session status 550e8400-e29b-41d4-a716-446655440000"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := resolveQuery(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				result, err := useCase.Status(ctx, query.StatusInput{Session: positionalSession(args)})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				// outer warnings/hints 固定为空：session 级注解只放 item 内，避免同一条事实出现两次。
				return cli.UnaryResult{
					Data: result.Data,
					Text: status.RenderItem(result.Data),
				}, nil
			}}
		},
	}
}

// ListModule 返回 `session list` 命令。
//
// 它是可收集 stream：默认 JSON 把全部会话聚合成 data 数组，NDJSON 逐条输出，text 逐项渲染。
// 排序在探测前完成（name 再 UUID），并发探测不会改变输出顺序；单个 Session 不可读只让该 item 变成
// 错误条目。空列表是 exit 0 的完整结果，并带一条不含 argv 的 `SESSION_CREATE_FIRST`。
func ListModule(deps Deps) cli.Module {
	collection := listCollection
	return cli.Module{
		Path:  []string{"session", "list"},
		Short: "List managed sessions with bounded live health",
		Descriptor: protocol.Descriptor{
			ID:          "session.list",
			DataVersion: dataVersion,
		},
		Collection:   &collection,
		MaxItemBytes: maxItemBytes,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.NoArgs
			cmd.Long = "List every w2x-managed session with its durable lifecycle and a bounded health probe.\n\n" +
				"Items are ordered by session name and then by immutable UUID before any probing, so concurrent " +
				"probes never reorder the output. Running sessions are probed read-only with a 2s per-item budget, " +
				"8 at a time, inside a 5s phase budget; stopped sessions make no network requests. A single " +
				"unreadable session becomes an error item instead of failing the whole command.\n\n" +
				"JSON is the default format and aggregates items into `data` (max 256 items / 4 MiB); exceeding " +
				"either limit is CLI_JSON_LIMIT_EXCEEDED with a `--format ndjson` rerun hint. `--format ndjson` " +
				"streams one item per line and is never subject to the collection limit. An empty list prints " +
				"`No w2x sessions.` in text format. Injected snapshot metadata is included as `durable.profiles` " +
				"(level/name/layer/path/digest), without rereading profile files." + identityRetryHelp
			cmd.Example = "  w2x session list\n" +
				"  w2x session list --format ndjson\n" +
				"  w2x session list --format text"
			return cli.Handler{Stream: func(ctx context.Context, _ []string, out cli.ItemSink) (cli.StreamEnd, error) {
				useCase, err := resolveQuery(ctx, deps)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				result, err := useCase.List(ctx)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				for _, item := range result.Items {
					if err := out.Emit(item.Data(), item.Text()); err != nil {
						return cli.StreamEnd{}, err
					}
				}
				return cli.StreamEnd{Warnings: result.Warnings, Hints: result.Hints}, nil
			}}
		},
	}
}

// resolveQuery 组装查询用例。
//
// 依赖解析放在参数解析成功之后：help、未知参数和非法格式都不会创建任何状态或访问进程。
func resolveQuery(ctx context.Context, deps Deps) (*query.UseCase, error) {
	resolved, err := deps.ResolveQuery(ctx)
	if err != nil {
		return nil, err
	}
	useCase, err := query.New(resolved)
	if err != nil {
		return nil, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Session query is not available", nil)
	}
	return useCase, nil
}
