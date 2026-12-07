// Package values 注册 `values` 命令组：add/update/remove/list/show。
//
// 首版不注册 apply/clear/reset/rebuild：recovery 固定复用 running 的 `rules rebuild` 与 stopped 的
// `session start --rebuild-rules`（见 docs/config-state.md §4）。
//
// 命令层只做 pflag 适配与输出投影；scope 解析、二选一输入校验、canonical 快照与物化都在
// internal/config/definition。
package values

import (
	"context"

	"github.com/spf13/cobra"

	"w2x/internal/app/configdeps"
	"w2x/internal/cli"
	"w2x/internal/commands/profileedit"
	"w2x/internal/config/definition"
	"w2x/internal/protocol"
)

// Group 返回 `values` 命令组的帮助说明。
func Group() cli.Group {
	return cli.Group{Path: []string{"values"}, Short: "Manage Values of a Session, Record or profile"}
}

// Runner 是 `values` 命令组需要的用例能力。
//
// 命令层只依赖这些方法：CLI 契约测试可以注入不触碰磁盘或 Whistle 的实现，生产装配注入
// `*definition.UseCase`。
type Runner interface {
	AddValue(ctx context.Context, input definition.AddValueInput) (definition.ValueMutationData, []protocol.Warning, error)
	UpdateValue(ctx context.Context, input definition.UpdateValueInput) (definition.ValueMutationData, []protocol.Warning, error)
	RemoveValue(ctx context.Context, input definition.RemoveValueInput) (definition.ValueMutationData, []protocol.Warning, error)
	ListValues(ctx context.Context, input definition.ListValuesInput) ([]definition.ValueSummary, []protocol.Warning, error)
	ShowValue(ctx context.Context, input definition.ShowValueInput) (definition.ValueShowData, []protocol.Warning, error)
}

// Deps 是命令层的依赖注入点。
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
			"Values commands are not available", nil)
	}
	return useCase, nil
}

// Modules 返回 `values` 命令组已实现的全部 leaf。
func Modules(deps Deps) []cli.Module {
	modules := []cli.Module{
		AddModule(deps),
		UpdateModule(deps),
		RemoveModule(deps),
		ListModule(deps),
		ShowModule(deps),
	}
	for i, m := range modules {
		modules[i] = profileedit.Decorate(m, deps.Profile)
	}
	return modules
}

// valuesUseCase 解析一次命令执行需要的用例入口。
func valuesUseCase(ctx context.Context, deps Deps) (Runner, error) { return deps.Resolve(ctx) }

// recordSelector 把 `--record` 投影成可选 Record name（提供即校验，空串不退回 Session scope）。
func recordSelector(cmd *cobra.Command, value string) *string {
	if !cmd.Flags().Changed("record") {
		return nil
	}
	return &value
}

// contentInput 把位置参数与 `--file` 投影成二选一输入。
//
// 位置参数用 `cmd.Flags().ArgsLenAtDash`/cobra 的 positional 切片判断是否出现：`values add name ""`
// 是合法的空 Value，必须与“没有提供”区分开，因此用 len(args)==2 判断而不是看字符串是否为空。
func contentInput(cmd *cobra.Command, args []string) definition.ValueInput {
	input := definition.ValueInput{}
	if len(args) == 2 {
		value := args[1]
		input.Value = &value
	}
	if cmd.Flags().Changed("file") {
		file, _ := cmd.Flags().GetString("file")
		input.File = &file
	}
	return input
}

// mutationResult 把用例结果投影成 CLI 结果。
func mutationResult(data definition.ValueMutationData, warnings []protocol.Warning,
) (cli.UnaryResult, error) {
	return cli.UnaryResult{
		Data:     data,
		Text:     definition.RenderValueMutationText(data),
		Warnings: warnings,
	}, nil
}

// addOrUpdateModules 返回 add/update 两个同形命令。
func addOrUpdateModules(deps Deps, update bool) cli.Module {
	name := "add"
	short := "Add one file-local Value"
	if update {
		name = "update"
		short = "Replace one existing file-local Value"
	}
	return cli.Module{
		Path:       []string{"values", name},
		Short:      short,
		Descriptor: protocol.Descriptor{ID: "values." + name, DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			var file string
			cmd.Args = cobra.RangeArgs(1, 2)
			cmd.Flags().StringVar(&file, "file", "", "Read Value content from a local regular file")
			cmd.Flags().StringVar(&record, "record", "", "Mutate an existing Record ValueSet")
			cmd.Long = "Add or replace one file-local Value.\n\n" +
				"The content comes from exactly one source: the positional <value> or --file <path>. Zero or " +
				"two sources return CLI_ARGUMENT_INVALID before any lock, revision or Whistle effect. --file " +
				"copies the bytes; no source path is stored. Content is opaque strict UTF-8 text with CRLF/CR " +
				"normalized to LF: an empty value is valid, a BOM is part of the content, and NUL bytes are " +
				"rejected (VALUE_INPUT_INVALID).\n\n" +
				"The result returns the scope-qualified reference (for example {w2x:session:flags}), which is " +
				"what Rules should use. Identical content returns changed=false and keeps updatedAt."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x values add flags '{\"enable\":false}'\n" +
				"  w2x values add patch.json --file ./patch.json\n" +
				"  w2x values update flags '{\"enable\":true}' --record login"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := valuesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				selection := recordSelector(cmd, record)
				content := contentInput(cmd, args)
				var data definition.ValueMutationData
				var warnings []protocol.Warning
				if update {
					data, warnings, err = useCase.UpdateValue(ctx, definition.UpdateValueInput{
						Name: args[0], Content: content, RecordName: selection,
					})
				} else {
					data, warnings, err = useCase.AddValue(ctx, definition.AddValueInput{
						Name: args[0], Content: content, RecordName: selection,
					})
				}
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return mutationResult(data, warnings)
			}}
		},
	}
}

// AddModule 返回 `values add` 命令。
func AddModule(deps Deps) cli.Module { return addOrUpdateModules(deps, false) }

// UpdateModule 返回 `values update` 命令。
func UpdateModule(deps Deps) cli.Module { return addOrUpdateModules(deps, true) }

// RemoveModule 返回 `values remove` 命令。
func RemoveModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"values", "remove"},
		Short:      "Remove one file-local Value",
		Descriptor: protocol.Descriptor{ID: "values.remove", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().StringVar(&record, "record", "", "Mutate an existing Record ValueSet")
			cmd.Long = "Remove one existing file-local Value.\n\n" +
				"A missing name returns VALUE_NOT_FOUND. w2x does not check remaining Rule references: rules " +
				"that still reference the physical key keep running with Whistle's native missing-value " +
				"semantics, and no tombstone or warning is created."
			cmd.Long += "\n\nOnline materialization checks runtime identity and capabilities before committing; globally disabled Rules fail with SESSION_RUNNING_UNHEALTHY. Offline Session, idle Record and profile edits do not probe Whistle."
			cmd.Example = "  w2x values remove flags"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := valuesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.RemoveValue(ctx, definition.RemoveValueInput{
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

// listCollection 是 `values list` 的 JSON 聚合策略。
var listCollection = cli.CollectionPolicy{
	MaxItems:  256,
	MaxBytes:  4 * 1024 * 1024,
	EmptyText: "No values.",
}

// ListModule 返回 `values list` 命令。
func ListModule(deps Deps) cli.Module {
	return cli.Module{
		Path:         []string{"values", "list"},
		Short:        "List file-local Values in the target scope",
		Descriptor:   protocol.Descriptor{ID: "values.list", DataVersion: 1},
		Collection:   &listCollection,
		MaxItemBytes: 64 * 1024,
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Flags().StringVar(&record, "record", "", "Read an existing Record ValueSet")
			cmd.Long = "List Value summaries in ascending logical-name order.\n\n" +
				"Items carry name, reference, bytes, digest and updatedAt but never the content; use " +
				"`values show` for that. An empty scope is a successful empty collection."
			cmd.Example = "  w2x values list\n  w2x values list --record login --format ndjson"
			rerun := func() []string {
				if !cmd.Flags().Changed("record") {
					return nil
				}
				// 聚合超限的 NDJSON 建议必须保留作用域，否则会列出 Session 而不是目标 Record。
				return []string{"--record", record}
			}
			return cli.Handler{RerunArgv: rerun, Stream: func(ctx context.Context, _ []string, out cli.ItemSink) (cli.StreamEnd, error) {
				useCase, err := valuesUseCase(ctx, deps)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				items, warnings, err := useCase.ListValues(ctx, definition.ListValuesInput{
					RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.StreamEnd{}, err
				}
				for _, item := range items {
					if err := out.Emit(item, definition.RenderValueSummaryText(item)); err != nil {
						return cli.StreamEnd{}, err
					}
				}
				return cli.StreamEnd{Warnings: warnings}, nil
			}}
		},
	}
}

// ShowModule 返回 `values show` 命令。
func ShowModule(deps Deps) cli.Module {
	return cli.Module{
		Path:       []string{"values", "show"},
		Short:      "Show one complete file-local Value",
		Descriptor: protocol.Descriptor{ID: "values.show", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var record string
			cmd.Args = cobra.ExactArgs(1)
			cmd.Flags().StringVar(&record, "record", "", "Read an existing Record ValueSet")
			cmd.Long = "Show one Value with its complete unredacted content.\n\n" +
				"A missing name returns VALUE_NOT_FOUND."
			cmd.Example = "  w2x values show flags"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				useCase, err := valuesUseCase(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				data, warnings, err := useCase.ShowValue(ctx, definition.ShowValueInput{
					Name: args[0], RecordName: recordSelector(cmd, record),
				})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     definition.RenderValueShowText(data),
					Warnings: warnings,
				}, nil
			}}
		},
	}
}
