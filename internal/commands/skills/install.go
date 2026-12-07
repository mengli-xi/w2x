package skills

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/skillinstall"
)

// InstallModule 注册两种 flavor 共有的薄入口安装命令；不选择 Session。
func InstallModule(deps skillinstall.Deps) cli.Module {
	return cli.Module{
		Path:       []string{"skills", "install"},
		Short:      "Install the discovery skill for selected agents, globally or in this project",
		Descriptor: protocol.Descriptor{ID: "skills.install", DataVersion: 1},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var agents []string
			var project bool
			cmd.Long = "Install a thin use-w2x entry point via npx skills@1.7.4 (network download; telemetry disabled).\n\nWithout --agent, terminal stdin and stderr are required to select agents and scope interactively.\nInteractive calls ignore upstream Agent-detection environment variables; file-based detection may still override interaction.\nBefore interactive add, w2x dismisses the one-time find-skills prompt (equivalent to No); unsafe lock updates produce a warning instead.\nExplicit --agent installs globally unless --project is set; --project requires --agent and uses cwd, not the repository root.\nRequires Node.js >=22.20.0 and npm/npx on PATH. The full guide stays in the current w2x binary.\nAgent directories and links are managed by skills CLI. After project installs, w2x removes only its own stale temporary-source lock entry; other entries and global locks remain managed by skills CLI."
			cmd.Flags().StringArrayVar(&agents, "agent", nil, "Target a skills@1.7.4 agent ID (repeatable; required outside a terminal)")
			cmd.Flags().BoolVar(&project, "project", false, "Install in the current directory instead of globally (requires --agent)")
			return cli.Handler{Unary: func(ctx context.Context, _ []string) (cli.UnaryResult, error) {
				result, err := skillinstall.Install(ctx, deps, skillinstall.Options{Agents: agents, Project: project, Stdin: cmd.InOrStdin(), Stderr: cmd.ErrOrStderr()})
				if err != nil {
					return cli.UnaryResult{}, err
				}
				names := result.Agents
				if len(result.AgentDisplayNames) > 0 {
					names = result.AgentDisplayNames
				}
				text := "Installed " + result.Skill + " for " + strings.Join(names, ", ") + " (" + result.Scope + ", cwd: " + result.Cwd + "; skills CLI " + result.SkillsCLIVersion + ").\n"
				for _, warning := range result.Warnings {
					text += "Warning [" + warning.Code + "]: " + warning.Message + "\n"
				}
				return cli.UnaryResult{Data: result, Warnings: result.Warnings, Text: text}, nil
			}}
		},
	}
}
