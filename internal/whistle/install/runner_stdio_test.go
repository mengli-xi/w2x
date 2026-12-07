package install

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

// TestRunnerReportsInterrupt 区分 Ctrl-C 的信号退出与其他故障，不把所有 -1 都当成取消。
func TestRunnerReportsInterrupt(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	for _, signal := range []string{"INT", "TERM"} {
		res, err := (ExecRunner{}).Run(context.Background(), Command{Path: "/bin/sh", Args: []string{"-c", "kill -" + signal + " $$"}})
		if err != nil || res.ExitCode != -1 || res.Interrupted != (signal == "INT") {
			t.Fatalf("signal=%s res=%+v err=%v", signal, res, err)
		}
	}
}

// TestRunnerForwardsStdioAndCapturesTail 验证真实 Runner 接线，确保转发不破坏尾部采集。
func TestRunnerForwardsStdioAndCapturesTail(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	var terminal bytes.Buffer
	res, err := (ExecRunner{}).Run(context.Background(), Command{Path: "/bin/sh", Args: []string{"-c", `read value; printf 'out:%s' "$value"; printf 'err:%s' "$value" >&2`}, Stdin: strings.NewReader("selection\n"), Stdout: &terminal, Stderr: &terminal, CaptureTail: true})
	if err != nil || res.ExitCode != 0 || string(res.Stdout) != "out:selection" || string(res.Stderr) != "err:selection" || !strings.Contains(terminal.String(), "out:selection") || !strings.Contains(terminal.String(), "err:selection") {
		t.Fatalf("res=%+v err=%v terminal=%q", res, err, &terminal)
	}
}
