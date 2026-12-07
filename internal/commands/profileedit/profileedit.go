// Package profileedit 是 rules/values 的 profile 参数适配层。
// 在原 Session handler 之前分流，带 --profile 时不会调用 Session Resolve 或接触 managed list。
package profileedit

import (
	"context"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"w2x/internal/cli"
	"w2x/internal/config/definition"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/profile"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
)

// Resolve 是 profile 存储的装配端口，与 Session 装配完全分离。
type Resolve func(context.Context) (*profile.Store, error)

// Decorate 只用于已授权的编辑/读取 leaf；reset/rebuild 不能调用本函数。
func Decorate(module cli.Module, resolve Resolve) cli.Module {
	if resolve == nil {
		resolve = profile.Default
	}
	bind := module.Bind
	module.Bind = func(cmd *cobra.Command) cli.Handler {
		base := bind(cmd)
		var raw string
		cmd.Flags().StringVar(&raw, "profile", "", "Read or edit an existing global/<name> or project/<name> profile (no Session access)")
		cmd.MarkFlagsMutuallyExclusive("profile", "record")
		// Cobra 的 flag-group 错误不是 typed protocol error；在同一参数边界先返回稳定 usage，
		// 而不是让框架把它当未知内部故障（且不能先开始 Session 诊断）。
		argsCheck := cmd.Args
		if argsCheck == nil {
			argsCheck = cobra.NoArgs
		}
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("profile") && cmd.Flags().Changed("record") {
				return protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid,
					"--profile and --record are mutually exclusive", protocol.Object{"arguments": []string{"profile", "record"}})
			}
			return argsCheck(cmd, args)
		}
		base.SkipSessionDiagnostics = func() bool { return cmd.Flags().Changed("profile") }
		cmd.Long += "\n\nWith --profile global/<name> or project/<name>, only the existing profile file is read or edited. No Session target is resolved, no revision is created and Whistle is never contacted. --record is mutually exclusive. Profile rule items have priority but no layer; digest identifies the whole profile. Profile-file lock contention returns SESSION_LOCKED with reasonCode/waitedMs; wait for the competing mutation and retry."
		prepare := func(ctx context.Context) (*profile.Store, discovery.Ref, error) {
			// 必须在装配前解析 selector；空 flag 不是 Session fallback。
			ref, err := discovery.Parse(raw)
			if err != nil {
				return nil, discovery.Ref{}, err
			}
			store, err := resolve(ctx)
			return store, ref, err
		}
		group, operation := module.Path[0], module.Path[1]
		if base.Unary != nil {
			unary := base.Unary
			base.Unary = func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				if !cmd.Flags().Changed("profile") {
					return unary(ctx, args)
				}
				store, ref, err := prepare(ctx)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				if operation == "show" {
					return show(store, ref, group, args[0])
				}
				if group == "rules" {
					return mutateRules(cmd, store, ref, operation, args)
				}
				return mutateValue(cmd, store, ref, operation, args)
			}
		} else {
			stream := base.Stream
			base.Stream = func(ctx context.Context, args []string, out cli.ItemSink) (cli.StreamEnd, error) {
				if !cmd.Flags().Changed("profile") {
					return stream(ctx, args, out)
				}
				store, ref, err := prepare(ctx)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				snapshot, err := store.Read(ref)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				if group == "rules" {
					for _, r := range snapshot.RuleItems() {
						if err := out.Emit(r, ruleText(r)); err != nil {
							return cli.StreamEnd{}, err
						}
					}
				} else {
					for _, v := range snapshot.ValueItems() {
						if err := out.Emit(v.ValueSummary, valueText(v.ValueSummary)); err != nil {
							return cli.StreamEnd{}, err
						}
					}
				}
				return cli.StreamEnd{}, nil
			}
			rerun := base.RerunArgv
			base.RerunArgv = func() []string {
				if cmd.Flags().Changed("profile") {
					return []string{"--profile", raw}
				}
				if rerun != nil {
					return rerun()
				}
				return nil
			}
		}
		return base
	}
	return module
}

func show(store *profile.Store, ref discovery.Ref, group, name string) (cli.UnaryResult, error) {
	if group == "rules" {
		if _, err := rules.NormalizeName(name); err != nil {
			return cli.UnaryResult{}, err
		}
	} else {
		if _, err := values.NormalizeName(name); err != nil {
			return cli.UnaryResult{}, err
		}
	}
	snapshot, err := store.Read(ref)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	if group == "rules" {
		for _, r := range snapshot.RuleItems() {
			if r.Name == name {
				return cli.UnaryResult{Data: r, Text: ruleText(r)}, nil
			}
		}
		return cli.UnaryResult{}, protocol.NewError(protocol.CategoryOperational, "RULE_NOT_FOUND", "Rule does not exist", protocol.Object{"name": name})
	}
	for _, v := range snapshot.ValueItems() {
		if v.Name == name {
			return cli.UnaryResult{Data: v, Text: valueText(v.ValueSummary) + "Value:\n" + v.Value + "\n"}, nil
		}
	}
	return cli.UnaryResult{}, protocol.NewError(protocol.CategoryOperational, "VALUE_NOT_FOUND", "Value does not exist", protocol.Object{"name": name})
}
func ruleText(r profile.RuleItem) string {
	return fmt.Sprintf("Rule: %s\nScope: profile\nProfile: %s\nPath: %s\nDigest: %s\nPriority: %d\nValue:\n%s\n", r.Name, r.Profile, r.Path, r.Digest, r.Priority, r.Value)
}
func valueText(v profile.ValueSummary) string {
	return fmt.Sprintf("Value: %s\nScope: profile\nProfile: %s\nPath: %s\nReference: %s\nBytes: %d\nDigest: %s\nValue digest: %s\n", v.Name, v.Profile, v.Path, v.Reference, v.Bytes, v.Digest, v.ValueDigest)
}

func mutateRules(cmd *cobra.Command, store *profile.Store, ref discovery.Ref, operation string, args []string) (cli.UnaryResult, error) {
	input := profile.RuleEditInput{Operation: operation}
	if len(args) > 0 {
		input.Name = args[0]
	}
	if len(args) > 1 {
		input.Value = args[1]
	}
	if cmd.Flags().Changed("priority") {
		raw, _ := cmd.Flags().GetString("priority")
		valid := raw != ""
		for _, c := range raw {
			if c < '0' || c > '9' {
				valid = false
			}
		}
		n, err := strconv.Atoi(raw)
		if err != nil || !valid {
			return cli.UnaryResult{}, protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid, "Rule priority must be an integer from 0 to 999", protocol.Object{"argument": "priority"})
		}
		if err := rules.ValidatePriority(n); err != nil {
			return cli.UnaryResult{}, err
		}
		input.Priority = &n
	}
	if operation == "apply" {
		parsed, err := profile.ParseApplyFile(definition.OSFiles{}, args[0])
		if err != nil {
			return cli.UnaryResult{}, err
		}
		input.Apply = parsed
		input.Merge, _ = cmd.Flags().GetBool("merge")
	}
	result, warnings, err := store.EditRules(ref, input)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	data := result.RulesData(operation)
	return cli.UnaryResult{Data: data, Text: fmt.Sprintf("Rules %s: changed=%t\n", operation, data.Changed) + profile.RenderMetadata(result.Metadata()), Warnings: warnings}, nil
}
func mutateValue(cmd *cobra.Command, store *profile.Store, ref discovery.Ref, operation string, args []string) (cli.UnaryResult, error) {
	input := profile.ValueEditInput{Operation: operation, Name: args[0]}
	if operation != "remove" {
		var value, file *string
		if len(args) == 2 {
			value = &args[1]
		}
		if cmd.Flags().Changed("file") {
			path, _ := cmd.Flags().GetString("file")
			file = &path
		}
		content, err := profile.ReadValueContent(definition.OSFiles{}, value, file)
		if err != nil {
			return cli.UnaryResult{}, err
		}
		input.Value = content
	}
	result, warnings, err := store.EditValue(ref, input)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	data := result.ValuesData(operation, input.Name)
	return cli.UnaryResult{Data: data, Text: fmt.Sprintf("Values %s: changed=%t\n", operation, data.Changed) + profile.RenderMetadata(result.Metadata()), Warnings: warnings}, nil
}
