// Package rules 注册 `rules` 命令组：apply/add/update/remove/clear/reset/list/show/rebuild。
//
// `rules reset --record` 只恢复当前 Round 开始时的 Record Rules revision（不恢复 Values）；实现属于
// Round 用例层，本包只做 pflag 适配。这些命令也不注册只接受 positional selector 的 `--session`：
// 目标固定按 `W2X_SESSION` > workspace attachment 解析（见 docs/rules-values-record.md §2）。
//
// 命令层只做 pflag 适配与输出投影：目标解析、mutation 锁、canonical revision、物化与 read-back 都在
// internal/config/definition。
package rules

import (
	"context"
	"strconv"

	"github.com/spf13/cobra"

	"w2x/internal/app/configdeps"
	"w2x/internal/cli"
	"w2x/internal/commands/profileedit"
	"w2x/internal/config/definition"
	domainrules "w2x/internal/config/rules"
	"w2x/internal/protocol"
)

// Group 返回 `rules` 命令组的帮助说明。
func Group() cli.Group {
	return cli.Group{Path: []string{"rules"}, Short: "Manage Rules of a Session, Record or profile"}
}

// Runner 是 `rules` 命令组需要的用例能力。
//
// 命令层只依赖这些方法：CLI 契约测试可以注入完全不触碰磁盘或 Whistle 的实现，生产装配注入
// `*definition.UseCase`。
type Runner interface {
	ApplyRules(ctx context.Context, input definition.ApplyRulesInput) (definition.RulesMutationData, []protocol.Warning, error)
	AddRule(ctx context.Context, input definition.AddRuleInput) (definition.RulesMutationData, []protocol.Warning, error)
	UpdateRule(ctx context.Context, input definition.UpdateRuleInput) (definition.RulesMutationData, []protocol.Warning, error)
	RemoveRule(ctx context.Context, input definition.RemoveRuleInput) (definition.RulesMutationData, []protocol.Warning, error)
	ClearRules(ctx context.Context, input definition.ClearRulesInput) (definition.RulesMutationData, []protocol.Warning, error)
	ResetRecordRules(ctx context.Context, input definition.RecordRoundsInput) (definition.RulesMutationData, []protocol.Warning, error)
	ListRules(ctx context.Context, input definition.ListRulesInput) ([]definition.RuleItem, []protocol.Warning, error)
	ShowRule(ctx context.Context, input definition.ShowRuleInput) (definition.RuleItem, []protocol.Warning, error)
	RebuildRules(ctx context.Context) (definition.RulesRebuildData, []protocol.Warning, error)
}

// Deps 是命令层的依赖注入点。
//
// Resolve 在参数解析成功后才调用：help、未知选项与非法位置参数都不会创建状态目录或访问 Whistle。
type Deps struct {
	// Profile 只装配文件存储，不复用 Session Resolve；nil 时使用生产实现。
	Profile profileedit.Resolve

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
			"Rules commands are not available", nil)
	}
	return useCase, nil
}

// Modules 返回 `rules` 命令组已实现的全部 leaf。
//
// 生产入口（`cmd/w2x`）与集成测试共用这一份列表。
func Modules(deps Deps) []cli.Module {
	modules := []cli.Module{
		ApplyModule(deps),
		AddModule(deps),
		UpdateModule(deps),
		RemoveModule(deps),
		ClearModule(deps),
		ResetModule(deps),
		ListModule(deps),
		ShowModule(deps),
		RebuildModule(deps),
	}
	for i, m := range modules {
		if m.Path[1] != "reset" && m.Path[1] != "rebuild" {
			modules[i] = profileedit.Decorate(m, deps.Profile)
		}
	}
	return modules
}

// rulesUseCase 解析一次命令执行需要的用例入口。
func rulesUseCase(ctx context.Context, deps Deps) (Runner, error) { return deps.Resolve(ctx) }

// recordSelector 把 `--record` 投影成可选 Record name。
//
// 没有提供返回 nil；提供了（包括 `--record=`）就原样返回，让空串走 RECORD_NAME_INVALID，而不是静默
// 退回 Session scope。
func recordSelector(cmd *cobra.Command, value string) *string {
	if !cmd.Flags().Changed("record") {
		return nil
	}
	return &value
}

// mutationResult 把用例结果投影成 CLI 结果。
func mutationResult(data definition.RulesMutationData, warnings []protocol.Warning,
) (cli.UnaryResult, error) {
	return cli.UnaryResult{
		Data:     data,
		Text:     definition.RenderRulesMutationText(data),
		Warnings: warnings,
	}, nil
}

// ApplyModule 返回 `rules apply` 命令。
func ApplyModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "apply"},
		Short:      "Replace or merge Rules from a strict JSON object file",
		Descriptor: protocol.Descriptor{ID: "rules.apply", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			var merge bool
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().BoolVar(&merge, "merge", false, "Merge JSON entries into the existing RuleSet")
			cmd.Flags().StringVar(&record, "record", "", "Mutate an existing Record RuleSet")
			cmd.Long = "Replace or merge the target RuleSet from a JSON object file.\n\n" +
				"The file must be one exact JSON object whose keys are rule names and whose values are Whistle " +
				"DSL strings; duplicate keys, non-string values, invalid UTF-8 and trailing content are rejected " +
				"before any revision exists. Without --merge the input replaces editable rules: Session-owned rules " +
				"are replaced while injected profile rules remain unchanged; Record/profile scopes replace all rules. " +
				"--merge keeps omitted rules and replaces same-name rules as whole " +
				"blocks while preserving existing priority and write sequence. New rules follow JSON key order with " +
				"priority 500. Replace uses key order with priority 500 for all rules. One apply creates at most " +
				"one revision, and identical effective content returns changed=false " +
				"without writing Whistle. Session-owned new names cannot start with global. or project.; merge may " +
				"use those names only to update an existing injected rule. Record/profile names are not restricted.\n\n" +
				"Writing a stopped Session only advances the local canonical state; `session start` converges the " +
				"managed lists. A running Session rewrites and reads back the managed list, and an externally " +
				"modified list returns MANAGED_RULES_DIRTY with `rules rebuild` as the repair entry."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x rules apply rules.json\n" +
				"  w2x rules apply rules.json --merge --record login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.ApplyRules(ctx, definition.ApplyRulesInput{
					File: args[0], Merge: merge, RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return mutationResult(data, warnings)
			}}
		},
	}
}

// AddModule 返回 `rules add` 命令。
func AddModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "add"},
		Short:      "Add one named Rule block",
		Descriptor: protocol.Descriptor{ID: "rules.add", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			var priority string
			cmd.Args = cobra.ExactArgs(2)
			cmd.Flags().StringVar(&priority, "priority", "", "Relative priority (0–999; default 500)")
			cmd.Flags().StringVar(&record, "record", "", "Mutate an existing Record RuleSet")
			cmd.Long = "Add one named Rule block.\n\n" +
				"The name must not exist yet (RULE_ALREADY_EXISTS otherwise). The value is the complete Whistle " +
				"DSL block; multi-line values are kept verbatim after CR/CRLF normalization. Priority defaults to 500; " +
				"higher priorities match first, ties keep write order. Session-owned new names cannot start with " +
				"global. or project.; these prefixes are reserved for injected profiles. Record/profile names are not restricted."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x rules add mock-login 'api.example.com/api/login statusCode://500'"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				selectedPriority, err := prioritySelector(cmd, priority)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.AddRule(ctx, definition.AddRuleInput{
					Name: args[0], Rule: args[1], Priority: selectedPriority, RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return mutationResult(data, warnings)
			}}
		},
	}
}

// UpdateModule 返回 `rules update` 命令。
func UpdateModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "update"},
		Short:      "Replace one existing named Rule block",
		Descriptor: protocol.Descriptor{ID: "rules.update", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			var priority string
			cmd.Args = cobra.ExactArgs(2)
			cmd.Flags().StringVar(&priority, "priority", "", "Relative priority (0–999; omitted preserves the current value)")
			cmd.Flags().StringVar(&record, "record", "", "Mutate an existing Record RuleSet")
			cmd.Long = "Replace one existing named Rule block with the complete given block.\n\n" +
				"The name must already exist (RULE_NOT_FOUND otherwise). The whole block is replaced; there is " +
				"no rename or line-level update. Without --priority, priority and write position are preserved. " +
				"Identical content returns changed=false and creates no revision."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x rules update mock-login 'api.example.com/api/login statusCode://418'"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				selectedPriority, err := prioritySelector(cmd, priority)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.UpdateRule(ctx, definition.UpdateRuleInput{
					Name: args[0], Rule: args[1], Priority: selectedPriority, RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return mutationResult(data, warnings)
			}}
		},
	}
}

// RemoveModule 返回 `rules remove` 命令。
func RemoveModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "remove"},
		Short:      "Remove one named Rule block",
		Descriptor: protocol.Descriptor{ID: "rules.remove", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().StringVar(&record, "record", "", "Mutate an existing Record RuleSet")
			cmd.Long = "Remove one existing named Rule block.\n\n" +
				"A missing name returns RULE_NOT_FOUND instead of a fake idempotent success."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x rules remove mock-login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.RemoveRule(ctx, definition.RemoveRuleInput{
					Name: args[0], RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return mutationResult(data, warnings)
			}}
		},
	}
}

// ClearModule 返回 `rules clear` 命令。
func ClearModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "clear"},
		Short:      "Clear editable Rules while preserving Session profile injections",
		Descriptor: protocol.Descriptor{ID: "rules.clear", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Flags().StringVar(&record, "record", "", "Mutate an existing Record RuleSet")
			cmd.Long = "Clear Session-owned rules while preserving injected rules, or clear all Record/profile rules.\n\n" +
				"Values are unchanged. A Session with only injected rules returns changed=false and a nonzero ruleCount. " +
				"Remove an injected rule explicitly with rules remove. Like `apply {}`, clear still enforces target " +
				"existence, lifecycle and active-Round admission checks."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x rules clear\n  w2x rules clear --record login"
			return cli.Handler{Unary: func(ctx context.Context, _ []string) (cli.UnaryResult, error) {
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.ClearRules(ctx, definition.ClearRulesInput{
					RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return mutationResult(data, warnings)
			}}
		},
	}
}

// ResetModule 返回 `rules reset` 命令。
func ResetModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "reset"},
		Short:      "Restore a Record's Rules to the active Round's start revision",
		Descriptor: protocol.Descriptor{ID: "rules.reset", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Flags().StringVar(&record, "record", "",
				"Restore the Rules of the named Record's active Round (required)")
			cmd.Long = "Restore the target Record's Rules to the revision recorded when its active Round started.\n\n" +
				"The command requires an active Round whose Record matches `--record`; Values are not restored. " +
				"It publishes a new monotonically increasing revision whose content equals the start revision " +
				"(recording operation `reset`, the round ID and `restoredFromRevision`) and materializes it " +
				"immediately with a read-back. Earlier revisions and the Round ledger are never rewritten."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Long += "\n\nUnchanged content still reconciles pending effects and checks drift; it only skips allocating a revision."
			cmd.Example = "  w2x rules reset --record login"
			return cli.Handler{Unary: func(ctx context.Context, _ []string) (cli.UnaryResult, error) {
				// `--record` 必填：缺失是 usage 错误，且必须在解析依赖、取锁或任何 effect 之前失败。
				if !cmd.Flags().Changed("record") {
					return cli.UnaryResult{}, protocol.NewError(protocol.CategoryUsage,
						protocol.CodeArgumentInvalid, "Command arguments are invalid",
						protocol.Object{"reason": "required", "argument": "record"})
				}
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.ResetRecordRules(ctx,
					definition.RecordRoundsInput{Name: record})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return mutationResult(data, warnings)
			}}
		},
	}
}

// listCollection 是 `rules list` 的 JSON 聚合策略。
//
// Rule value 可能很大，因此单 item 上限与聚合上限都必须显式：超限时框架返回
// CLI_JSON_LIMIT_EXCEEDED 并给出改用 NDJSON 的 hint，而不是截断数组。
var listCollection = cli.CollectionPolicy{
	MaxItems:  256,
	MaxBytes:  4 * 1024 * 1024,
	EmptyText: "No rules.",
}

// ListModule 返回 `rules list` 命令。
func ListModule(deps Deps) cli.Module {
	return cli.Module{
		Path:         []string{"rules", "list"},
		Short:        "List canonical Rules in the target scope",
		Descriptor:   protocol.Descriptor{ID: "rules.list", DataVersion: 2},
		Collection:   &listCollection,
		MaxItemBytes: 256 * 1024,
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Flags().StringVar(&record, "record", "", "Read an existing Record RuleSet")
			cmd.Long = "List the canonical Rules of the target scope in effective order (priority descending, then write sequence ascending).\n\n" +
				"Each item includes relative priority, source layer, the complete, unredacted DSL block and the revision it belongs to. An empty " +
				"scope is a successful empty collection. The command is read-only: it does not take the mutation " +
				"lock or repair pending materialization."
			cmd.Example = "  w2x rules list\n  w2x rules list --record login --format ndjson"
			runner := func(ctx context.Context) ([]definition.RuleItem, []protocol.Warning, error) {
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return nil, nil, err
				}
				return useCase.ListRules(ctx, definition.ListRulesInput{RecordName: recordSelector(cmd, record)})
			}
			rerun := func() []string {
				if !cmd.Flags().Changed("record") {
					return nil
				}
				// 聚合超限的 NDJSON 建议必须保留作用域，否则会列出 Session 而不是目标 Record。
				return []string{"--record", record}
			}
			return cli.Handler{RerunArgv: rerun, Stream: func(ctx context.Context, _ []string, out cli.ItemSink) (cli.StreamEnd, error) {
				items, warnings, err := runner(ctx)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				for _, item := range items {
					if err := out.Emit(item, definition.RenderRuleItemText(item)); err != nil {
						return cli.StreamEnd{}, err
					}
				}
				return cli.StreamEnd{Warnings: warnings}, nil
			}}
		},
	}
}

// ShowModule 返回 `rules show` 命令。
func ShowModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "show"},
		Short:      "Show one canonical Rule block",
		Descriptor: protocol.Descriptor{ID: "rules.show", DataVersion: 2},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().StringVar(&record, "record", "", "Read an existing Record RuleSet")
			cmd.Long = "Show one canonical Rule block with its relative priority, source layer and complete value.\n\n" +
				"A missing name returns RULE_NOT_FOUND. The value may contain sensitive configuration; the " +
				"output is not redacted."
			cmd.Example = "  w2x rules show mock-login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				item, warnings, err := useCase.ShowRule(ctx, definition.ShowRuleInput{
					Name: args[0], RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     item,
					Text:     definition.RenderRuleItemText(item),
					Warnings: warnings,
				}, nil
			}}
		},
	}
}

// RebuildModule 返回 `rules rebuild` 命令。
func RebuildModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"rules", "rebuild"},
		Short:      "Verify and repair the running session's managed Rules artifacts",
		Descriptor: protocol.Descriptor{ID: "rules.rebuild", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Long = "Verify and repair the w2x-managed Whistle lists of a running Session.\n\n" +
				"The command compares every expected artifact with the local canonical revision and rewrites " +
				"only the drifted ones; when everything already matches it only verifies (changed=false). It " +
				"never touches Whistle Default, unknown named lists or Whistle global Values, and it does not " +
				"change any canonical revision.\n\n" +
				"A stopped Session returns SESSION_NOT_RUNNING and must use `session start --rebuild-rules`. " +
				"While a Round is active the command returns SESSION_BUSY; converge the Round first."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x rules rebuild"
			return cli.Handler{Unary: func(ctx context.Context, _ []string) (cli.UnaryResult, error) {
				useCase, err := rulesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.RebuildRules(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     definition.RenderRulesRebuildText(data),
					Warnings: warnings,
				}, nil
			}}
		},
	}
}

// prioritySelector 严格解析十进制相对优先级；显式空值不能被当作未指定。
func prioritySelector(cmd *cobra.Command, raw string) (*int, error) {
	if !cmd.Flags().Changed("priority") {
		return nil, nil
	}
	valid := raw != ""
	for _, digit := range raw {
		if digit < '0' || digit > '9' {
			valid = false
		}
	}
	priority, err := strconv.Atoi(raw)
	if !valid || err != nil {
		return nil, protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid,
			"Rule priority must be an integer from 0 to 999", protocol.Object{"argument": "priority"})
	}
	if err := domainrules.ValidatePriority(priority); err != nil {
		return nil, err
	}
	return &priority, nil
}
