package skillinstall

import (
	"strings"
	"w2x/internal/protocol"
)

// agentIDs 来自 skills@1.7.4 的 agents 表（npm 包 dist/cli.mjs）。
// 固定列表让非法值在任何联网/写盘前按 usage 拒绝；上游把非法 agent 与安装故障都报 exit 1。
// 这里只保留 ID，不复制各 Agent 的目录、探测或 symlink 规则。
const agentIDs = `aider-desk amp antigravity antigravity-cli astrbot autohand-code augment bob claude-code openclaw cline codearts-agent codebuddy codemaker codestudio codex command-code continue cortex crush cursor deepagents devin dexto droid eve firebender forgecode fx gemini-cli github-copilot goose grok hermes-agent inference-sh jazz junie iflow-cli kilo kimchi kimi-code-cli kiro-cli kode lingma loaf mcpjam minimax-code mistral-vibe moxby mux opencode openhands ona pi posit-assistant qoder qoder-cn qwen-code replit reasonix rovodev roo sarvam-code tabnine-cli terramind tinycloud trae trae-cn warp windsurf zed zcode zencoder zenflow neovate pochi promptscript adal universal`

// agentDetectionEnv 来自 skills@1.7.4 的 dist/_chunks/libs/@vercel/detect-agent.mjs。
// 用户已通过终端准入选择交互时，移除全部检测变量，避免上游强制 yes 和当前 Agent。
// /opt/.devin 等文件探测不属于环境变量，不能通过本清单抑制。
const agentDetectionEnv = `AI_AGENT ANTIGRAVITY_AGENT AUGMENT_AGENT CLAUDE_CODE CLAUDE_CODE_IS_COWORK CLAUDECODE CODEX_CI CODEX_SANDBOX CODEX_THREAD_ID COPILOT_ALLOW_ALL COPILOT_GITHUB_TOKEN COPILOT_MODEL CURSOR_AGENT CURSOR_EXTENSION_HOST_ROLE CURSOR_TRACE_ID GEMINI_CLI OPENCODE_CLIENT REPL_ID`

// withoutAgentDetection 只过滤交互 add/list 的子进程环境，不修改调用方环境或 Agent 路径覆盖变量。
func withoutAgentDetection(env []string) []string {
	result := make([]string, 0, len(env))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		if !strings.Contains(" "+agentDetectionEnv+" ", " "+key+" ") {
			result = append(result, item)
		}
	}
	return result
}

// Agents 校验固定版本支持的 ID，保序去重；空列表不指定任何 Agent。
// 显式空值、通配符、别名和大小写变体均不是 agent ID。
func Agents(input []string) ([]string, error) {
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
