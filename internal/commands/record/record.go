// Package record 注册 `record` 命令组的全部 leaf：create（别名 new）、remove、list、status、
// rounds、start、stop、abort。
//
// Round 生命周期（start/stop/abort/rounds）已由 `internal/config/definition` 实现：本包只做 pflag
// 适配与输出投影。`status`/`rounds`/`start`/`stop`/`abort` 的 descriptor 是 dataVersion 2（Round
// 改为规则激活账本，ADR 0017 R22）。
package record

import (
	"context"

	"github.com/spf13/cobra"

	"w2x/internal/app/configdeps"
	"w2x/internal/cli"
	"w2x/internal/config/definition"
	"w2x/internal/protocol"
)

// Group 返回 `record` 命令组的帮助说明。
func Group() cli.Group {
	return cli.Group{Path: []string{"record"}, Short: "Manage reusable Record definitions in a session"}
}

// Runner 是 `record` 定义命令需要的用例能力。
//
// 命令层只依赖这些方法：CLI 契约测试可以注入不触碰磁盘或 Whistle 的实现，生产装配注入
// `*definition.UseCase`。
type Runner interface {
	CreateRecord(ctx context.Context, input definition.CreateRecordInput) (definition.RecordCreateData, []protocol.Warning, error)
	RemoveRecord(ctx context.Context, input definition.RemoveRecordInput) (definition.RecordRemoveData, []protocol.Warning, error)
	ListRecords(ctx context.Context) ([]definition.RecordListItem, []protocol.Warning, error)
	StatusRecord(ctx context.Context, input definition.RecordStatusInput) (definition.RecordStatusData, []protocol.Warning, error)
	ListRounds(ctx context.Context, input definition.RecordRoundsInput) ([]definition.RecordRoundListItem, []protocol.Warning, error)
	StartRound(ctx context.Context, input definition.RecordStartInput) (definition.RecordStartData, []protocol.Warning, error)
	StopRound(ctx context.Context, input definition.RecordLifecycleInput) (definition.RecordRoundLifecycleData, []protocol.Warning, error)
	AbortRound(ctx context.Context, input definition.RecordLifecycleInput) (definition.RecordRoundLifecycleData, []protocol.Warning, []protocol.Hint, error)
}

// Deps 是命令层的依赖注入点。
type Deps struct {
	// Resolve 组装一次命令执行需要的用例入口。
	//
	// 接收命令 ctx：装配出来的 Locker 把它当作锁等待的取消源，排队等待期间收到 SIGINT/SIGTERM
	// 会立即返回 CLI_COMMAND_CANCELLED。
	Resolve func(ctx context.Context) (Runner, error)
}

// DefaultDeps 返回生产依赖。
func DefaultDeps() Deps { return Deps{Resolve: defaultRunner} }

// defaultRunner 用生产装配构造用例入口。
func defaultRunner(ctx context.Context) (Runner, error) {
	resolved, err := configdeps.Default(ctx)
	if err != nil {
		return nil, err
	}
	useCase, err := definition.New(resolved)
	if err != nil {
		return nil, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Record commands are not available", nil)
	}
	return useCase, nil
}

// Modules 返回 `record` 命令组已实现的全部 leaf。
//
// 生产入口（`cmd/w2x`）与集成测试共用这一份列表。
func Modules(deps Deps) []cli.Module {
	return []cli.Module{
		CreateModule(deps),
		RemoveModule(deps),
		ListModule(deps),
		StatusModule(deps),
		RoundsModule(deps),
		StartModule(deps),
		StopModule(deps),
		AbortModule(deps),
	}
}

// recordUseCase 解析一次命令执行需要的用例入口。
func recordUseCase(ctx context.Context, deps Deps) (Runner, error) { return deps.Resolve(ctx) }

// CreateModule 返回 `record create` 命令。
func CreateModule(deps Deps) cli.Module {
	return cli.Module{
		Path: []string{"record", "create"},
		// `record new` 是既有别名：旧脚本与文档仍在使用，保留它比让 Agent 猜另一套拼写更安全。
		Aliases:    []string{"new"},
		Short:      "Create an idle Record definition",
		Descriptor: protocol.Descriptor{ID: "record.create", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.ExactArgs(1)
			cmd.Long = "Create an idle Record definition in the resolved Session.\n\n" +
				"Records must be created explicitly; rules/values never create one implicitly. The definition " +
				"starts with an empty RuleSet and ValueSet at revision 0. A duplicate name returns " +
				"RECORD_NAME_IN_USE (no fake idempotent success) and reaching the per-Session Record limit " +
				"returns RECORD_LIMIT_EXCEEDED before any directory is created.\n\n" +
				"`record new` is accepted as an alias of `record create`."
			cmd.Example = "  w2x record create login\n  w2x record new login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := recordUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.CreateRecord(ctx, definition.CreateRecordInput{Name: args[0]})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     definition.RenderRecordCreateText(data),
					Warnings: warnings,
				}, nil
			}}
		},
	}
}

// RemoveModule 返回 `record remove` 命令。
func RemoveModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"record", "remove"},
		Short:      "Remove an idle Record definition",
		Descriptor: protocol.Descriptor{ID: "record.remove", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var force bool
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().BoolVar(&force, "force", false, "Delete the Record's Round history as well")
			cmd.Long = "Remove one idle Record definition and its owned Rule/Value history.\n\n" +
				"A Record with Round history requires --force (RECORD_HAS_ROUNDS); a Record that is currently " +
				"active returns RECORD_ACTIVE even with --force. Removing is a rename into a quarantine " +
				"directory followed by a bounded delete, so the name becomes reusable immediately. Whistle's " +
				"request cache and any recorded traffic are never touched; leftover quarantine content is " +
				"reported as RECORD_QUARANTINE_CLEANUP_FAILED without blocking the removal."
			cmd.Example = "  w2x record remove login\n  w2x record remove login --force"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := recordUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.RemoveRecord(ctx, definition.RemoveRecordInput{
					Name: args[0], Force: force,
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     definition.RenderRecordRemoveText(data),
					Warnings: warnings,
				}, nil
			}}
		},
	}
}

// listCollection 是 `record list` 的 JSON 聚合策略。
var listCollection = cli.CollectionPolicy{
	MaxItems:  256,
	MaxBytes:  4 * 1024 * 1024,
	EmptyText: "No records.",
}

// ListModule 返回 `record list` 命令。
func ListModule(deps Deps) cli.Module {
	return cli.Module{
		Path:         []string{"record", "list"},
		Short:        "List Record definitions in the resolved session",
		Descriptor:   protocol.Descriptor{ID: "record.list", DataVersion: 1},
		Collection:   &listCollection,
		MaxItemBytes: 64 * 1024,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Long = "List Record definitions in ascending name order.\n\n" +
				"The command does not probe Whistle. Each item is read inside one stable window; if a Record " +
				"directory is replaced while reading, the whole command fails with RECORD_CHANGED instead of " +
				"returning a mixed view."
			cmd.Example = "  w2x record list\n  w2x record list --format ndjson"
			return cli.Handler{Stream: func(ctx context.Context, _ []string, out cli.ItemSink) (cli.StreamEnd, error) {
				useCase, err := recordUseCase(ctx, deps)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				items, warnings, err := useCase.ListRecords(ctx)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				for _, item := range items {
					if err := out.Emit(item, definition.RenderRecordListText(item)); err != nil {
						return cli.StreamEnd{}, err
					}
				}
				return cli.StreamEnd{Warnings: warnings}, nil
			}}
		},
	}
}

// StatusModule 返回 `record status` 命令。
func StatusModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"record", "status"},
		Short:      "Show one Record definition and its Rounds",
		Descriptor: protocol.Descriptor{ID: "record.status", DataVersion: 2},
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.ExactArgs(1)
			cmd.Long = "Show one Record definition, its open Round and its most recent terminal Round.\n\n" +
				"`activeRound` comes from the session's open-Round pointer plus that Round's ledger; `lastRound` " +
				"is the most recent terminal ledger. A missing or inconsistent ledger fails closed with " +
				"ROUND_STATE_INVALID instead of pretending there was no history."
			cmd.Example = "  w2x record status login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := recordUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.StatusRecord(ctx, definition.RecordStatusInput{Name: args[0]})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     definition.RenderRecordStatusText(data),
					Warnings: warnings,
				}, nil
			}}
		},
	}
}

// roundsCollection 是 `record rounds` 的 JSON 聚合策略。
//
// 与 `record list` 使用同一口径：Round 账本单条 256 KiB、历史最多 4096 条，聚合上限按可收集 stream
// 的既有约定固定为 256 条 / 4 MiB，超限时提示改用 NDJSON。
var roundsCollection = cli.CollectionPolicy{
	MaxItems:  256,
	MaxBytes:  4 * 1024 * 1024,
	EmptyText: "No rounds.",
}

// RoundsModule 返回 `record rounds` 命令。
func RoundsModule(deps Deps) cli.Module {
	return cli.Module{
		Path:         []string{"record", "rounds"},
		Short:        "List the Round history of one Record",
		Descriptor:   protocol.Descriptor{ID: "record.rounds", DataVersion: 2},
		Collection:   &roundsCollection,
		MaxItemBytes: 64 * 1024,
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.ExactArgs(1)
			cmd.Long = "List the immutable Round ledger of one Record in descending sequence order.\n\n" +
				"The command does not probe Whistle: a Round is a rule-activation ledger and no longer owns " +
				"traffic, so the ledger is the complete deliverable fact."
			cmd.Example = "  w2x record rounds login\n  w2x record rounds login --format ndjson"
			return cli.Handler{Stream: func(ctx context.Context, args []string, out cli.ItemSink) (cli.StreamEnd, error) {
				useCase, err := recordUseCase(ctx, deps)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				items, warnings, err := useCase.ListRounds(ctx, definition.RecordRoundsInput{Name: args[0]})
				if err != nil {
					return cli.StreamEnd{}, err
				}
				for _, item := range items {
					if err := out.Emit(item, definition.RenderRecordRoundItemText(item)); err != nil {
						return cli.StreamEnd{}, err
					}
				}
				return cli.StreamEnd{Warnings: warnings}, nil
			}}
		},
	}
}

// StartModule 返回 `record start` 命令。
func StartModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"record", "start"},
		Short:      "Start a new Round for an idle Record",
		Descriptor: protocol.Descriptor{ID: "record.start", DataVersion: 2},
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.ExactArgs(1)
			cmd.Long = "Start a new Round and activate this Record's Rules and Values.\n\n" +
				"The command requires a running, healthy session with no open Round. Its local commit point is " +
				"the session's `registering` pointer: the Record list is materialized and read back afterwards, " +
				"and only then does the Round become `active`. `ready: true` means the local rules are verified " +
				"effective; it does not establish a traffic-observation boundary. An interrupted start can be " +
				"retried with the same command or converged with `record abort`."
			cmd.Example = "  w2x record start login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := recordUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.StartRound(ctx, definition.RecordStartInput{Name: args[0]})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     definition.RenderRecordStartText(data),
					Warnings: warnings,
				}, nil
			}}
		},
	}
}

// StopModule 返回 `record stop` 命令。
func StopModule(deps Deps) cli.Module {
	return lifecycleModule(deps, "stop", 2, "Stop and finalize the active Record Round",
		"Converge the active Round with a normal `stopped` terminal.\n\n"+
			"The command requires a running, healthy session; when Whistle is unreachable it fails and hints at "+
			"`record abort`. Order is fixed: publish the `completing` fence, remove the Record list and read it "+
			"back, write the terminal ledger plus Record counters, then clear the session pointer. Re-running "+
			"after a crash converges to the same terminal.")
}

// AbortModule 返回 `record abort` 命令。
func AbortModule(deps Deps) cli.Module {
	return lifecycleModule(deps, "abort", 2, "Abort the active Record Round without draining",
		"Converge the active Round as `aborted`/`user-abort`.\n\n"+
			"When Whistle is healthy the Record list is removed and read back (cleanup verified). When the "+
			"process is proven gone (birth identity missing/reused and its old identity nonce no longer "+
			"served) cleanup is deferred to the next `session start`, which removes the leftover Record list "+
			"and clears the `recordCleanupPending` marker. An unproven process is never treated as gone.")
}

// lifecycleModule 构造 `record stop`/`record abort` 的命令模块。
//
// 两个 leaf 的输入与输出形状相同，只有 descriptor、帮助文本与用例方法不同；共用构造器保证它们不会
// 各自漂移出一套参数或文本。
func lifecycleModule(deps Deps, operation string, dataVersion int, short, long string) cli.Module {
	return cli.Module{
		Path:       []string{"record", operation},
		Short:      short,
		Descriptor: protocol.Descriptor{ID: "record." + operation, DataVersion: dataVersion},
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Args = cobra.ExactArgs(1)
			cmd.Long = long + "\n\nAfter a terminal ledger is committed, retries preserve its facts, repair Record counters and only then clear the Session pointer; they do not repeat runtime cleanup."
			cmd.Example = "  w2x record " + operation + " login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := recordUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				input := definition.RecordLifecycleInput{Name: args[0]}
				var (
					data     definition.RecordRoundLifecycleData
					warnings []protocol.Warning
					hints    []protocol.Hint
				)
				if operation == "stop" {
					data, warnings, err = useCase.StopRound(ctx, input)
				} else {
					data, warnings, hints, err = useCase.AbortRound(ctx, input)
				}
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     definition.RenderRecordRoundLifecycleText(operation, data),
					Warnings: warnings,
					Hints:    hints,
				}, nil
			}}
		},
	}
}
