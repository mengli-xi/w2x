package skillinstall

import (
	"strings"
	"w2x/internal/protocol"
)

// agentIDs 来自 skills@1.7.4 的 agents 表（npm 包 dist/cli.mjs）。
// 固定列表让非法值在任何联网/写盘前按 usage 拒绝；上游把非法 agent 与安装故障都报 exit 1。
// 这里只保留 ID，不复制各 Agent 的目录、探测或 symlink 规则。
const agentIDs = `aider-desk amp antigravity antigravity-cli astrbot autohand-code augment bob claude-code openclaw cline codearts-agent codebuddy codemaker codestudio codex command-code continue cortex crush cursor deepagents devin dexto droid eve firebender forgecode fx gemini-cli github-copilot goose grok hermes-agent inference-sh jazz junie iflow-cli kilo kimchi kimi-code-cli kiro-cli kode lingma loaf mcpjam minimax-code mistral-vibe moxby mux opencode openhands ona pi posit-assistant qoder qoder-cn qwen-code replit reasonix rovodev roo sarvam-code tabnine-cli terramind tinycloud trae trae-cn warp windsurf zed zcode zencoder zenflow neovate pochi promptscript adal universal`

// Agents 校验固定版本支持的 ID，保序去重；nil 表示采用默认的 Claude Code 与 Codex。
// 显式空值、通配符、别名和大小写变体均不是 agent ID。
func Agents(input []string) ([]string, error) {
	if input == nil {
		return []string{"claude-code", "codex"}, nil
	}
	result := make([]string, 0, len(input))
	seen := map[string]bool{}
	for _, id := range input {
		if id == "" || !strings.Contains(" "+agentIDs+" ", " "+id+" ") || strings.ContainsAny(id, " \t\n\r") {
			return nil, protocol.NewError(protocol.CategoryUsage, CodeAgentInvalid,
				"Use an agent ID supported by skills@"+Version, protocol.Object{})
		}
		if !seen[id] {
			result = append(result, id)
			seen[id] = true
		}
	}
	return result, nil
}
