package skillinstall

import (
	"testing"

	"w2x/internal/whistle/install"
)

// TestSpinnerCancellationReceipt 覆盖固定版本实际退出钩子的 ANSI 输出、覆盖旧帧与 ASCII 回执，不匹配普通日志。
func TestSpinnerCancellationReceipt(t *testing.T) {
	for _, tc := range []struct {
		text      string
		cancelled bool
	}{
		{"\x1b[?25h\x1b[32m◇\x1b[39m  Canceled\r\n\x1b[?25h", true},
		{"◒  Installing skills…\x1b[1G\x1b[0J\x1b[32m◇\x1b[39m  Canceled\r\n", true},
		{"\x1b[31m■\x1b[39m  Canceled\n", true},
		{"o  Canceled\n", true},
		{"x  Canceled\n", true},
		{"Canceled", false},
		{"Previously Canceled operation", false},
		{"also  Canceled", false},
		{"◇  Canceled requests: 0\n", false},
		{"◇  Installation complete\n", false},
	} {
		for _, stream := range []string{"stdout", "stderr"} {
			res := install.Result{}
			if stream == "stdout" {
				res.Stdout = []byte(tc.text)
			} else {
				res.Stderr = []byte(tc.text)
			}
			if got := installerCancelled(res); got != tc.cancelled {
				t.Fatalf("stream=%s text=%q cancelled=%v", stream, tc.text, got)
			}
		}
	}
}
