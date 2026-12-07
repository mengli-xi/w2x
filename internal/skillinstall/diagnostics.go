package skillinstall

import (
	"regexp"
	"strings"
	"unicode"

	"w2x/internal/whistle/install"
)

var ansi = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
var diagnosticURL = regexp.MustCompile(`(?i)\b(?:https?|ftp)://[^\s]+`)
var sensitiveLine = regexp.MustCompile(`(?i)(auth|token|password|passwd|cookie|secret|bearer|credential|api.?key|private.?key|^[A-Za-z_][A-Za-z_0-9]*=)`)

// diagnosticTail 在截断前脱敏：URL（含 userinfo/query）、凭据行、环境值都不能进入公开错误。
// 不打印底层 Go error；移除控制字符，避免终端转义。它只保留诊断尾部，不转储环境。
func diagnosticTail(res install.Result, env []string, limit int) string {
	raw := ansi.ReplaceAllString(string(res.Stdout)+"\n"+string(res.Stderr), "")
	raw = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, raw)
	lines := strings.Split(raw, "\n")
	for i, line := range lines {
		if sensitiveLine.MatchString(line) {
			lines[i] = "<redacted>"
		} else {
			lines[i] = diagnosticURL.ReplaceAllString(line, "<redacted-url>")
		}
	}
	raw = strings.Join(lines, "\n")
	for _, item := range env {
		_, value, ok := strings.Cut(item, "=")
		if ok && len(value) >= 4 {
			raw = strings.ReplaceAll(raw, value, "<redacted>")
		}
	}
	raw = strings.TrimSpace(raw)
	if len(raw) > limit {
		raw = raw[len(raw)-limit:]
	}
	return strings.ToValidUTF8(raw, "")
}
