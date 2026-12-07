// Package skillinstall 生成薄入口并委托固定版本的 skills CLI 安装。
// 本包不推导 Agent 路径、不管理链接或 lock、不导出完整指南，也不读取 Session。
package skillinstall

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/whistle/install"
	bundled "w2x/skills"
)

// Version 是唯一允许执行的 skills CLI 版本。
const Version = "1.7.4"

// 稳定错误码：agent 非法为 usage，其余为 operational；取消沿用 CLI_COMMAND_CANCELLED。
const (
	CodeAgentInvalid         = "SKILL_AGENT_INVALID"
	CodeInstallerUnavailable = "SKILL_INSTALLER_UNAVAILABLE"
	CodeInstallFailed        = "SKILL_INSTALL_FAILED"
	CodeInstallTimeout       = "SKILL_INSTALL_TIMEOUT"
)

// Limits 约束整次安装（含 Node 预检）与公开诊断输出，不新增公开配置开关。
type Limits struct {
	Timeout         time.Duration
	OutputTailBytes int
}

// DefaultLimits 返回允许 npm 下载的有界预算与诊断尾部上限。
func DefaultLimits() Limits { return Limits{Timeout: 3 * time.Minute, OutputTailBytes: 4096} }

// Deps 注入文档、环境和子进程；临时文件只在本次私有目录里读写。
type Deps struct {
	Documents func() (bundled.Documents, error)
	Runtime   install.Deps
	Env       []string
	TempRoot  string
	Limits    Limits
}

// DefaultDeps 接当前环境；不探测或创建 Agent 目录。
func DefaultDeps() Deps {
	return Deps{Documents: bundled.Load, Runtime: install.DefaultDeps(), Env: os.Environ(), Limits: DefaultLimits()}
}

// Outcome 是安装回执。上游只报告 canonical 路径，无法可靠对应逐 Agent 目标，因此不填路径。
type Outcome struct {
	Skill            string   `json:"skill"`
	Agents           []string `json:"agents"`
	SkillsCLIVersion string   `json:"skillsCliVersion"`
}

// Install 预检后写 0700 临时目录，以 argv 调 npx，再等进程树收尾后删源目录。
// 超时或失败可能已经写入部分 Agent 目录；不自动重试、回滚或删除上游拥有的资源。
func Install(ctx context.Context, d Deps, input []string) (out Outcome, err error) {
	agents, err := Agents(input)
	if err != nil {
		return out, err
	}
	if d.Limits.Timeout <= 0 || d.Limits.OutputTailBytes <= 0 {
		panic("skillinstall: invalid limits")
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, d.Limits.Timeout)
	defer cancel()
	classify := func(err error, res install.Result, stage string) error {
		if parent.Err() != nil {
			return parent.Err()
		}
		details := protocol.Object{"stage": stage}
		if tail := diagnosticTail(res, d.Env, d.Limits.OutputTailBytes); tail != "" {
			details["outputTail"] = tail
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return failure(CodeInstallTimeout, "Skill installation timed out; some agents may already be installed", details)
		}
		if res.ExitCode != 0 {
			details["exitCode"] = res.ExitCode
		}
		return failure(CodeInstallFailed, "Skill installation failed; some agents may already be installed", details)
	}
	if err := ctx.Err(); err != nil {
		return out, classify(err, install.Result{}, "preflight")
	}
	npx := install.FindExecutable(d.Runtime, "npx")
	if npx == "" {
		return out, unavailable("npx-not-found")
	}
	if _, _, e := install.ResolveNode(ctx, d.Runtime, ">=22.20.0"); e != nil {
		if ctx.Err() != nil {
			return out, classify(e, install.Result{}, "node")
		}
		var nodeErr *protocol.Error
		if errors.As(e, &nodeErr) {
			details := protocol.Object{"reason": nodeErr.Code}
			for _, key := range []string{"version", "required"} {
				if value, ok := nodeErr.Details[key]; ok {
					details[key] = value
				}
			}
			return out, installerUnavailable(details)
		}
		return out, unavailable("node-unavailable")
	}
	docs, e := d.Documents()
	if e != nil {
		return out, failure(CodeInstallFailed, "Bundled skill could not be read", protocol.Object{"stage": "document"})
	}
	content, e := bundled.EntryPoint(docs)
	if e != nil {
		return out, failure(CodeInstallFailed, "Bundled skill metadata is invalid", protocol.Object{"stage": "document"})
	}
	temp, e := os.MkdirTemp(d.TempRoot, "w2x-skill-")
	if e != nil {
		return out, failure(CodeInstallFailed, "Skill source directory could not be created", protocol.Object{"stage": "prepare"})
	}
	defer func() {
		// Runner 保证不再写源目录后才返回；清理失败不能静默伪装成成功。
		if e := os.RemoveAll(temp); e != nil {
			err = errors.Join(err, failure(CodeInstallFailed, "Temporary skill source could not be removed", protocol.Object{"stage": "cleanup"}))
		}
	}()
	source := filepath.Join(temp, bundled.Name)
	if e = os.Mkdir(source, 0700); e == nil {
		e = os.WriteFile(filepath.Join(source, bundled.DefaultFile), content, 0600)
	}
	if e != nil {
		return out, failure(CodeInstallFailed, "Skill source could not be written", protocol.Object{"stage": "prepare"})
	}
	args := []string{"--yes", "skills@" + Version, "add", temp, "--global", "--agent"}
	args = append(args, agents...)
	// --json 让上游在部分失败时也返回非零；普通输出模式只打印错误，可能仍 exit 0。
	args = append(args, "--skill", bundled.Name, "--yes", "--json")
	res, e := d.Runtime.Runner.Run(ctx, install.Command{Path: npx, Args: args, Dir: temp, Env: installerEnv(d.Env), CaptureTail: true})
	if e != nil || res.ExitCode != 0 || ctx.Err() != nil {
		return out, classify(e, res, "npx")
	}
	if !installed(res.Stdout) {
		return out, classify(nil, res, "result")
	}
	return Outcome{Skill: bundled.Name, Agents: agents, SkillsCLIVersion: Version}, nil
}

// installed 只接受固定版本末尾的 JSON 成功回执。--json 前仍会打印 summary，不能直接解码整个 stdout。
func installed(stdout []byte) bool {
	text := strings.TrimSpace(string(stdout))
	if i := strings.LastIndex(text, "\n["); i >= 0 {
		text = text[i+1:]
	}
	var result []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Scope  string `json:"scope"`
	}
	return json.Unmarshal([]byte(text), &result) == nil && len(result) == 1 && result[0].Name == bundled.Name && result[0].Status == "installed" && result[0].Scope == "global"
}

// installerEnv 替换已有同名变量，调用者不能通过重复环境项重新开启遥测。
func installerEnv(env []string) []string {
	result := make([]string, 0, len(env)+2)
	for _, item := range env {
		if !strings.HasPrefix(item, "DISABLE_TELEMETRY=") && !strings.HasPrefix(item, "DO_NOT_TRACK=") {
			result = append(result, item)
		}
	}
	return append(result, "DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1")
}

func unavailable(reason string) error { return installerUnavailable(protocol.Object{"reason": reason}) }

func installerUnavailable(details protocol.Object) error {
	return protocol.NewError(protocol.CategoryOperational, CodeInstallerUnavailable,
		"Skill installer requires Node.js >=22.20.0 and npx on PATH", details).WithHints(protocol.Hint{Code: "SKILL_INSTALL_NODE", Kind: protocol.HintRecovery, Message: "Install Node.js >=22.20.0 with npm/npx and put them on PATH."})
}

func failure(code, message string, details protocol.Object) error {
	return protocol.NewError(protocol.CategoryOperational, code, message, details).WithHints(protocol.Hint{Code: "SKILL_INSTALL_RETRY", Kind: protocol.HintRecovery, Message: "Check Node/npm and network access, then retry w2x skills install. Partial installs may remain; use npx skills@1.7.4 remove use-w2x -g to remove them."})
}
