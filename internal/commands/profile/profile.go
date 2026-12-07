// Package profile 注册 Session 外的 profile create/remove/list/show/save 命令。
// 只有 save 解析 ambient Session，其余命令完全本地，不装配 Session 或 Whistle 依赖。
package profile

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"w2x/internal/app/configdeps"
	"w2x/internal/cli"
	"w2x/internal/config/definition"
	domain "w2x/internal/profile"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
)

// Exporter 提供一致的 Session scope 配置快照，调用返回时不得仍持 Session 锁。
type Exporter interface {
	ExportSessionProfile(context.Context) (domain.Content, []protocol.Warning, error)
}

// Deps 将文件存储与 Session 导出分别装配；非 save 路径不得调用 Export。
type Deps struct {
	Store  func(context.Context) (*domain.Store, error)
	Export func(context.Context) (Exporter, error)
}

// DefaultDeps 返回生产装配，不在构造时读取任何状态。
func DefaultDeps() Deps {
	return Deps{Store: domain.Default, Export: func(ctx context.Context) (Exporter, error) {
		deps, err := configdeps.Default(ctx)
		if err != nil {
			return nil, err
		}
		return definition.New(deps)
	}}
}

// Group 返回 profile 命令组帮助。
func Group() cli.Group {
	return cli.Group{Path: []string{"profile"}, Short: "Manage reusable Rules and Values outside Sessions"}
}

var collection = cli.CollectionPolicy{MaxItems: 256, MaxBytes: 4 * 1024 * 1024, EmptyText: "No profiles."}

// Modules 返回全部已实现 leaf，不注册任何 Session 注入选项。
func Modules(deps Deps) []cli.Module {
	result := []cli.Module{}
	for _, operation := range []string{"create", "remove", "list", "show", "save"} {
		m := module(deps, operation)
		if operation != "save" {
			bind := m.Bind
			m.Bind = func(cmd *cobra.Command) cli.Handler {
				h := bind(cmd)
				h.SkipSessionDiagnostics = func() bool { return true }
				return h
			}
		}
		result = append(result, m)
	}
	return result
}
func module(deps Deps, operation string) cli.Module {
	m := cli.Module{Path: []string{"profile", operation}, Descriptor: protocol.Descriptor{ID: "profile." + operation, DataVersion: 1}, Short: map[string]string{"create": "Create an empty global/<name> or project/<name> profile", "remove": "Remove a profile file (keep directories)", "list": "List global and nearest project profiles", "show": "Show complete profile Rules and Values", "save": "Save Session scope Rules and Values to a profile"}[operation]}
	if operation == "list" {
		m.Collection = &collection
		m.MaxItemBytes = 64 * 1024
	}
	m.Bind = func(cmd *cobra.Command) cli.Handler {
		merge := false
		force := false
		if operation != "list" {
			cmd.Args = cobra.ExactArgs(1)
		}
		if operation == "remove" {
			cmd.Flags().BoolVar(&force, "force", false, "Remove an owned regular file with invalid content; never bypass path or write-permission safety")
		}
		if operation == "save" {
			cmd.Flags().BoolVar(&merge, "merge", false, "Overwrite same-name entries in place and append new rules")
		}
		cmd.Long = m.Short + ".\n\nSelectors must include global/ or project/. Files use schemaVersion 1, relative rule priorities 0–999 (default 500), private permissions and atomic replacement. Profile edits never affect an existing Session. Profile-file lock contention returns SESSION_LOCKED with reasonCode/waitedMs; wait for the competing mutation and retry."
		if operation == "save" {
			cmd.Long += "\nSave resolves W2X_SESSION > nearest workspace attachment, exports Session scope only (not Records), replaces by default and creates a missing target. --merge preserves existing rule positions, replacing same-name content and priority. Save excludes injected Rules and Values by origin, even after update, not by name prefix."
		}
		if operation == "remove" {
			cmd.Long += "\n--force only recovers invalid content of a regular file owned by the current user. Symlinks, directories and files writable by group/other are refused. The receipt has invalid=true and no digest when the content could not be decoded."
		}
		if operation == "list" {
			return cli.Handler{Stream: func(ctx context.Context, _ []string, out cli.ItemSink) (cli.StreamEnd, error) {
				store, err := deps.Store(ctx)
				if err != nil {
					return cli.StreamEnd{}, err
				}
				snapshots, err := store.List()
				if err != nil {
					return cli.StreamEnd{}, err
				}
				for _, s := range snapshots {
					if err := out.Emit(s.Summary(), domain.RenderMetadata(s.Metadata())+fmt.Sprintf("Rules: %d\nValues: %d\n", len(s.Content.Rules), len(s.Content.Values))); err != nil {
						return cli.StreamEnd{}, err
					}
				}
				return cli.StreamEnd{}, nil
			}}
		}
		return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
			ref, err := discovery.Parse(args[0])
			if err != nil {
				return cli.UnaryResult{}, err
			}
			store, err := deps.Store(ctx)
			if err != nil {
				return cli.UnaryResult{}, err
			}
			// 目标路径的 usage 预检须先于 Session 解析；HOME 不能被当成新项目目录。
			if _, err := store.Dirs.Path(ref, operation == "create" || operation == "save"); err != nil {
				return cli.UnaryResult{}, err
			}
			if operation == "show" {
				s, err := store.Read(ref)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				d := s.Show()
				return cli.UnaryResult{Data: d, Text: domain.RenderShow(d)}, nil
			}
			var r domain.Result
			var warnings []protocol.Warning
			switch operation {
			case "create":
				r, warnings, err = store.Create(ref)
			case "remove":
				r, warnings, err = store.Remove(ref, force)
			case "save":
				source, resolveErr := deps.Export(ctx)
				if resolveErr != nil {
					return cli.UnaryResult{}, resolveErr
				}
				content, sourceWarnings, exportErr := source.ExportSessionProfile(ctx)
				if exportErr != nil {
					return cli.UnaryResult{}, exportErr
				}
				r, warnings, err = store.Save(ref, content, merge)
				warnings = append(sourceWarnings, warnings...)
			}
			if err != nil {
				return cli.UnaryResult{}, err
			}
			text := domain.RenderMetadata(r.Metadata()) + fmt.Sprintf("Changed: %t\n", r.Changed)
			if r.Invalid {
				text += "Invalid content removed: true\n"
			}
			return cli.UnaryResult{Data: r.Data(), Text: text, Warnings: warnings}, nil
		}}
	}
	return m
}
