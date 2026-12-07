// Package skillinstall 生成薄入口并委托固定版本的 skills CLI 安装。
// 本包不推导 Agent 路径、不管理链接、不导出完整指南，也不读取 Session。
// 项目安装后只删除指向本次临时源的 lock 条目；交互 add 前关闭 find-skills 一次性提示，
// 其余全局 lock 生命周期仍归上游管理。
package skillinstall

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

// 稳定错误码：Agent/范围选择错误为 usage，安装故障为 operational；取消沿用 CLI_COMMAND_CANCELLED。
const (
	CodeAgentInvalid         = "SKILL_AGENT_INVALID"
	CodeAgentRequired        = "SKILL_AGENT_REQUIRED"
	CodeScopeInvalid         = "SKILL_SCOPE_INVALID"
	CodeInstallerUnavailable = "SKILL_INSTALLER_UNAVAILABLE"
	CodeInstallFailed        = "SKILL_INSTALL_FAILED"
	CodeInstallTimeout       = "SKILL_INSTALL_TIMEOUT"
)

// Limits 约束非交互安装、交互前后检查与公开诊断；用户交互不计入超时。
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
	// IsTerminal 在 IO 边界判定终端；测试可注入，不依赖真实终端。
	IsTerminal func(any) bool
	WorkDir    func() (string, error)
}

// DefaultDeps 接当前环境；不探测或创建 Agent 目录。
func DefaultDeps() Deps {
	return Deps{Documents: bundled.Load, Runtime: install.DefaultDeps(), Env: os.Environ(), Limits: DefaultLimits(), IsTerminal: isTerminal, WorkDir: os.Getwd}
}

// Options 是调用方显式选择的目标和交互 IO；项目范围只认当前工作目录。
type Options struct {
	Agents  []string
	Project bool
	Stdin   io.Reader
	Stderr  io.Writer
}

// Outcome 是安装回执；交互显示名与显式 ID 分开，不推导逐 Agent 目标路径。
type Outcome struct {
	Skill             string   `json:"skill"`
	Agents            []string `json:"agents,omitempty"`
	AgentDisplayNames []string `json:"agentDisplayNames,omitempty"`
	Scope             string   `json:"scope"`
	Cwd               string   `json:"cwd"`
	SkillsCLIVersion  string   `json:"skillsCliVersion"`
	// Warnings 由命令层放入协议 envelope，不混入安装 data。
	Warnings []protocol.Warning `json:"-"`
}

func isTerminal(stream any) bool {
	file, ok := stream.(*os.File)
	if !ok {
		return false
	}
	return install.IsTerminal(file)
}

// Install 预检后写 0700 临时目录，以 argv 调 npx，再等进程树收尾后删源目录。
// 超时或失败可能已经写入部分 Agent 目录；不自动重试、回滚或删除上游拥有的资源。
func Install(ctx context.Context, d Deps, options Options) (out Outcome, err error) {
	agents, err := Agents(options.Agents)
	if err != nil {
		return out, err
	}
	interactive := len(agents) == 0
	if interactive {
		if options.Project {
			return out, protocol.NewError(protocol.CategoryUsage, CodeScopeInvalid,
				"--project requires an explicit --agent", protocol.Object{}).WithHints(protocol.Hint{Code: "SKILL_PROJECT_AGENT", Kind: protocol.HintRecovery, Message: "Use w2x skills install --project --agent claude-code, or omit --project to select the scope interactively."})
		}
		if d.IsTerminal == nil || !d.IsTerminal(options.Stdin) || !d.IsTerminal(options.Stderr) {
			return out, protocol.NewError(protocol.CategoryUsage, CodeAgentRequired,
				"Non-interactive skill installation requires --agent", protocol.Object{}).WithHints(protocol.Hint{Code: "SKILL_SELECT_AGENT", Kind: protocol.HintRecovery, Message: "Use w2x skills install --agent claude-code --agent codex (add --project for the current directory)."})
		}
	}
	if d.Limits.Timeout <= 0 || d.Limits.OutputTailBytes <= 0 {
		panic("skillinstall: invalid limits")
	}
	cwd, e := d.WorkDir()
	if e != nil {
		return out, failure(CodeInstallFailed, "Current directory could not be resolved", protocol.Object{"stage": "prepare"})
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, d.Limits.Timeout)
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
	args := []string{"--yes", "skills@" + Version, "add", temp}
	scope := "global"
	if options.Project {
		scope = "project"
	}
	if !interactive {
		if !options.Project {
			args = append(args, "--global")
		}
		args = append(args, "--agent")
		args = append(args, agents...)
	}
	args = append(args, "--skill", bundled.Name)
	env := d.Env
	if interactive {
		env = withoutAgentDetection(env)
	}
	command := install.Command{Path: npx, Dir: cwd, Env: installerEnv(env), CaptureTail: true}
	if interactive {
		// 预检结束后解除总时限；用户选择时间不受下载预算限制，取消仍由 Runner 收尾。
		cancel()
		ctx = parent
		command.Stdin, command.Stdout, command.Stderr = options.Stdin, options.Stderr, options.Stderr
		command.Terminal, _ = options.Stdin.(*os.File)
	} else {
		// --json 让上游在部分失败时也返回非零；普通模式可能只打印错误却仍 exit 0。
		args = append(args, "--yes", "--json")
	}
	command.Args = args
	var promptWarnings []protocol.Warning
	if interactive {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		promptWarnings = dismissFindSkillsPrompt(d.Env, cwd)
	}
	res, e := d.Runtime.Runner.Run(ctx, command)
	// 仅 w2x 自身中断或父 context 结束时不能再核对；上游回执可能来自安装后的可选步骤。
	if interactive && res.Interrupted {
		return out, cancelledInstallation()
	}
	if parent.Err() != nil || !interactive && (e != nil || res.ExitCode != 0 || ctx.Err() != nil) {
		return out, classify(e, res, "npx")
	}
	out = Outcome{Skill: bundled.Name, Agents: agents, Scope: scope, Cwd: cwd, SkillsCLIVersion: Version, Warnings: promptWarnings}
	if interactive {
		// 不论 add 退出码或取消/失败回执，先核对两个范围，以本次源的实际安装结果为准。
		ctx, cancel = context.WithTimeout(parent, d.Limits.Timeout)
		defer cancel()
		out.Agents = nil
		var matches []listedSkill
		for _, checkScope := range []string{"project", "global"} {
			command.Args = []string{"--yes", "skills@" + Version, "list", "--json"}
			if checkScope == "global" {
				command.Args = append(command.Args, "-g")
			}
			command.Stdin, command.Stdout, command.Stderr, command.Terminal = nil, nil, nil, nil
			check, checkErr := d.Runtime.Runner.Run(ctx, command)
			if checkErr != nil || check.ExitCode != 0 || ctx.Err() != nil {
				return out, classify(checkErr, check, "verify-"+checkScope)
			}
			var entries []listedSkill
			if json.Unmarshal(check.Stdout, &entries) != nil {
				return out, classify(nil, check, "verify-"+checkScope)
			}
			for _, entry := range entries {
				if entry.Name == bundled.Name && entry.Scope == checkScope && entry.SourceType == "local" && sameSource(cwd, entry.Source, temp) && len(entry.Agents) > 0 {
					matches = append(matches, entry)
				}
			}
		}
		if len(matches) != 1 {
			if installerCancelled(res) {
				return out, cancelledInstallation()
			}
			if e != nil || res.ExitCode != 0 {
				return out, classify(e, res, "npx")
			}
			return out, classify(nil, install.Result{}, "verify-result")
		}
		out.Scope, out.AgentDisplayNames = matches[0].Scope, matches[0].Agents
		if e != nil || installerReportedError(res) {
			out.Warnings = append(out.Warnings, protocol.Warning{
				Code:    "SKILL_INSTALLER_REPORTED_ERROR",
				Message: "use-w2x is installed, but skills CLI subsequently reported an error or cancellation (for example, in an optional follow-up step). Review the skills CLI output above.",
			})
		}
	} else if !installed(res.Stdout, scope) {
		return out, classify(nil, res, "result")
	}
	if out.Scope == "project" {
		out.Warnings = append(out.Warnings, cleanProjectLock(cwd, temp)...)
	}
	return out, nil
}

// installed 只接受固定版本末尾的 JSON 成功回执。--json 前仍会打印 summary，不能直接解码整个 stdout。
func installed(stdout []byte, scope string) bool {
	text := strings.TrimSpace(string(stdout))
	if i := strings.LastIndex(text, "\n["); i >= 0 {
		text = text[i+1:]
	}
	var result []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Scope  string `json:"scope"`
	}
	return json.Unmarshal([]byte(text), &result) == nil && len(result) == 1 && result[0].Name == bundled.Name && result[0].Status == "installed" && result[0].Scope == scope
}

// listedSkill 只解码核对需要的固定版本字段；不把上游显示名当作 ID。
type listedSkill struct {
	Name       string   `json:"name"`
	Scope      string   `json:"scope"`
	Agents     []string `json:"agents"`
	Source     string   `json:"source"`
	SourceType string   `json:"sourceType"`
}

// sameSource 将上游相对 cwd 的 local source 规范化；macOS 的临时目录可能经符号链接访问。
func sameSource(cwd, source, temp string) bool {
	if source == "" {
		return false
	}
	if !filepath.IsAbs(source) {
		source = filepath.Join(cwd, source)
	}
	source, temp = filepath.Clean(source), filepath.Clean(temp)
	if source == temp {
		return true
	}
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil {
		return false
	}
	resolvedTemp, err := filepath.EvalSymlinks(temp)
	return err == nil && resolved == resolvedTemp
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
	return protocol.NewError(protocol.CategoryOperational, code, message, details).WithHints(protocol.Hint{Code: "SKILL_INSTALL_RETRY", Kind: protocol.HintRecovery, Message: "Check Node/npm and network access, then retry with explicit --agent IDs. Partial installs may remain; use npx skills@1.7.4 remove use-w2x (-g for global) in the installation directory to remove them."})
}
