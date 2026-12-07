package skillinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"w2x/internal/whistle/install"
)

// TestAgentEnvironmentThroughInstall 通过实际安装分流验证 add 和两次 list 都移除 Agent 检测变量，显式路径保留原环境。
func TestAgentEnvironmentThroughInstall(t *testing.T) {
	// 固定版 detect-agent.mjs 全部 process.env 读取项；含凭据名的值也只用合成 fixture。
	keys := strings.Fields("AI_AGENT ANTIGRAVITY_AGENT AUGMENT_AGENT CLAUDE_CODE CLAUDE_CODE_IS_COWORK CLAUDECODE CODEX_CI CODEX_SANDBOX CODEX_THREAD_ID COPILOT_ALLOW_ALL COPILOT_GITHUB_TOKEN COPILOT_MODEL CURSOR_AGENT CURSOR_EXTENSION_HOST_ROLE CURSOR_TRACE_ID GEMINI_CLI OPENCODE_CLIENT REPL_ID")
	base := []string{"KEEP=value", "CLAUDE_CONFIG_DIR=/isolated/claude", "AI_AGENT_EXTRA=keep"}
	input := append([]string{}, base...)
	for _, key := range keys {
		input = append(input, key+"=fixture")
	}
	input = append(input, "AI_AGENT=second", "CLAUDECODE=second", "DISABLE_TELEMETRY=0", "DO_NOT_TRACK=0")
	original := append([]string{}, input...)
	for _, interactive := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "interactive"}[interactive], func(t *testing.T) {
			calls := 0
			source := ""
			d := fixture(t, func(_ context.Context, command install.Command) (install.Result, error) {
				calls++
				want := append([]string{}, base...)
				if !interactive {
					want = append(want, input[len(base):len(input)-2]...)
				}
				want = append(want, "DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1")
				if !reflect.DeepEqual(command.Env, want) {
					t.Fatalf("stage=%s env=%q want=%q", command.Args[2], command.Env, want)
				}
				if command.Args[2] == "add" {
					source = command.Args[3]
					return install.Result{Stdout: []byte(successOutput)}, nil
				}
				if len(command.Args) == 4 {
					return install.Result{Stdout: []byte("[]")}, nil
				}
				raw, _ := json.Marshal([]listedSkill{{Name: "use-w2x", Scope: "global", Source: source, SourceType: "local", Agents: []string{"Codex"}}})
				return install.Result{Stdout: raw}, nil
			})
			d.Env = input
			d.IsTerminal = func(any) bool { return true }
			options := Options{Agents: []string{"codex"}}
			if interactive {
				options = Options{Stdin: strings.NewReader(""), Stderr: &bytes.Buffer{}}
			}
			out, err := Install(context.Background(), d, options)
			wantCalls := 1
			if interactive {
				wantCalls = 3
			}
			if err != nil || out.Scope != "global" || calls != wantCalls {
				t.Fatalf("out=%+v err=%v calls=%d", out, err, calls)
			}
			if !reflect.DeepEqual(d.Env, original) {
				t.Fatal("caller environment was mutated")
			}
		})
	}
}
