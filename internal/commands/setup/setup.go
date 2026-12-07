// Package setup 实现 w2x setup：安装 w2x 私有的 Whistle 运行时，并报告最终解析到的安装。
//
// 它只做参数装配与输出投影，真正的安装与解析在 internal/whistle/install；依赖由调用方注入，
// 因此本包的测试不联网、不跑真实 npm、不依赖本机是否装了 Whistle。
package setup

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/whistle/install"
)

// dataVersion 是 setup 输出形状的版本；data 字段变化时递增。
const dataVersion = 1

// Module 返回 setup 命令。
//
// deps 由调用方注入：生产用 install.DefaultDeps()，测试用内存文件系统与假子进程。
func Module(deps install.Deps) cli.Module {
	return cli.Module{
		Path:  []string{"setup"},
		Short: "Install the private Whistle runtime and report the resolved installation",
		Descriptor: protocol.Descriptor{
			ID:          "setup",
			DataVersion: dataVersion,
		},
		Bind: func(cmd *cobra.Command) cli.Handler {
			cmd.Long = "Install the Whistle version supported by w2x into the w2x private directory " +
				"(~/.w2x/runtime/whistle/<version>) and report which installation is now in use.\n\n" +
				"Node.js is not installed by w2x; it must already be on PATH. " +
				"An existing w2x-managed installation that passes verification is left untouched.\n\n" +
				"The state root must be a real directory owned by the current user (0700). " +
				"Existing roots lose group/other permissions only. Old state is not migrated; " +
				"use the old version to stop or kill all Sessions before upgrading."
			return cli.Handler{Unary: func(ctx context.Context, _ []string) (cli.UnaryResult, error) {
				return run(ctx, deps)
			}}
		},
	}
}

// run 先安装（幂等）再解析，保证输出的 whistle 字段描述的是本次 setup 之后真正会被使用的安装。
func run(ctx context.Context, deps install.Deps) (cli.UnaryResult, error) {
	outcome, err := install.Install(ctx, deps)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	installation, err := install.Resolve(ctx, deps)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	projected := project(outcome, installation)
	return cli.UnaryResult{Data: projected, Text: renderText(projected)}, nil
}

// data 是 setup 的 data 形状（descriptor setup/dataVersion 1）。
type data struct {
	Changed bool        `json:"changed"`
	Whistle whistleData `json:"whistle"`
	Node    nodeData    `json:"node"`
}

// whistleData 只暴露 Agent 需要的安装事实；mainEntry、数据根等内部路径不进公开输出。
type whistleData struct {
	Version         string `json:"version"`
	StartingVersion string `json:"startingVersion"`
	PackageRoot     string `json:"packageRoot"`
	CliEntry        string `json:"cliEntry"`
	Source          string `json:"source"`
}

// nodeData 是冻结进 Session 的 Node 事实。
type nodeData struct {
	Executable string `json:"executable"`
	Version    string `json:"version"`
}

// project 把安装结果投影成对外 data，字段顺序即输出顺序。
func project(outcome install.InstallOutcome, installation install.Installation) data {
	return data{
		Changed: outcome.Changed,
		Whistle: whistleData{
			Version:         installation.Version,
			StartingVersion: installation.StartingVersion,
			PackageRoot:     installation.PackageRoot,
			CliEntry:        installation.CliEntry,
			Source:          string(installation.Source),
		},
		Node: nodeData{Executable: installation.NodeExecutable, Version: installation.NodeVersion},
	}
}

// renderText 生成 text 格式的给人读的几行输出。
func renderText(d data) string {
	var b strings.Builder
	fmt.Fprintf(&b, "changed: %t\n", d.Changed)
	fmt.Fprintf(&b, "whistle: %s (starting %s, source %s)\n", d.Whistle.Version, d.Whistle.StartingVersion, d.Whistle.Source)
	fmt.Fprintf(&b, "packageRoot: %s\n", d.Whistle.PackageRoot)
	fmt.Fprintf(&b, "cliEntry: %s\n", d.Whistle.CliEntry)
	fmt.Fprintf(&b, "node: %s (%s)\n", d.Node.Version, d.Node.Executable)
	return b.String()
}
