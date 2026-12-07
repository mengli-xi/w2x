package skillinstall

import (
	"context"
	"strings"

	"w2x/internal/protocol"
	"w2x/internal/whistle/install"
)

// installerCancelled 识别 skills@1.7.4 的取消回执，而非把所有 exit 0 或包含 Canceled 的文本视为成功/取消。
// @clack/core block() 在 spinner 阶段吞掉 Ctrl-C 后 exit(0)，退出钩子仍写出带颜色的「◇  Canceled」。
func installerCancelled(result install.Result) bool {
	if result.Interrupted || result.ExitCode == 130 {
		return true
	}
	// 上游 cursor.to(0) 固定写 ESC[1G；把覆盖旧帧的边界转成换行，再移除颜色/光标序列。
	text := strings.ReplaceAll(string(result.Stdout)+"\n"+string(result.Stderr), "\x1b[1G", "\n")
	text = strings.ReplaceAll(ansi.ReplaceAllString(text, ""), "\r", "\n")
	if strings.Contains(text, "Installation cancelled") {
		return true
	}
	for _, line := range strings.Split(text, "\n") {
		// ◇/o 来自 exit(0) 钩子，■/x 来自显式取消；ASCII 符号用于不支持 Unicode 的终端。
		switch strings.TrimSpace(line) {
		case "◇  Canceled", "o  Canceled", "■  Canceled", "x  Canceled":
			return true
		}
	}
	return false
}

// installerReportedError 只用于安装已核对成功后的 warning，不用上游失败回执否定已安装的事实。
// skills@1.7.4 的 Installation failed 可能来自后续步骤，普通含 Canceled 的日志仍不算取消回执。
func installerReportedError(result install.Result) bool {
	return result.ExitCode != 0 || installerCancelled(result) ||
		strings.Contains(ansi.ReplaceAllString(string(result.Stdout)+"\n"+string(result.Stderr), ""), "Installation failed")
}

// cancelledInstallation 保留 errors.Is(context.Canceled)，同时明确安装阶段取消可能已有不可回滚的部分写入。
func cancelledInstallation() error {
	return protocol.Wrap(context.Canceled, protocol.CategoryOperational, protocol.CodeCancelled,
		"Skill installation was cancelled; some agents may already be installed", protocol.Object{"stage": "npx"}).WithHints(protocol.Hint{
		Code: "SKILL_INSTALL_INSPECT", Kind: protocol.HintRecovery,
		Message: "Inspect the selected project or global skill directories before retrying. Partial installs may remain; w2x does not roll them back.",
	})
}
