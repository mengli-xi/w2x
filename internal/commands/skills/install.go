package skills

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/skillinstall"
)

// InstallModule 注册两种 flavor 共有的用户级薄入口安装命令；不选择 Session。
func InstallModule(deps skillinstall.Deps) cli.Module {
	return cli.Module{
		Path:       []string{"skills", "install"},
		Short:      "Install the discovery skill globally for Claude Code and Codex",
		Descriptor: protocol.Descriptor{ID: "skills.install", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var agents []string
			cmd.Long = "Install a thin use-w2x entry point globally via npx skills@1.7.4 (network download; telemetry disabled).\n\nRequires Node.js >=22.20.0 and npm/npx on PATH. The full guide stays in the current w2x binary.\nAgent directories, links and lock files are managed by skills CLI, not w2x."
			cmd.Flags().StringArrayVar(&agents, "agent", nil, "Target a skills@1.7.4 agent ID (repeatable; default: claude-code and codex)")
			return cli.Handler{Unary: func(ctx context.Context, _ []string) (cli.UnaryResult, error) {
				result, err := skillinstall.Install(ctx, deps, agents)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{Data: result, Text: "Installed " + result.Skill + " for " + strings.Join(result.Agents, ", ") + " (skills CLI " + result.SkillsCLIVersion + ").\n"}, nil
			}}
		},
	}
}
