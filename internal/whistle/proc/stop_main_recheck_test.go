package proc

import (
	"context"
	"syscall"
	"testing"
	"time"

	"w2x/internal/process"
)

// TestStopRechecksMainBeforeStopCommand 主进程未冻结，子孙收尾期间它可能退出或换身份。
// w2 stop 会按 metadata 发信号，调用前必须重验主进程 birth，不能把陈旧 PID 交给 starting。
func TestStopRechecksMainBeforeStopCommand(t *testing.T) {
	for _, state := range []string{"missing", "reused", "unknown"} {
		t.Run(state, func(t *testing.T) {
			f := newStopFixture(t)
			rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: f.childPID, PPID: 4242}}
			signal := f.signalRecorder(true)
			a := f.adapterWithTopology(fakeTopology{rows: rows}, func(pid int, sig syscall.Signal) error {
				err := signal(pid, sig)
				if sig == syscall.SIGTERM {
					switch state {
					case "missing":
						f.identity.remove(4242)
					case "reused":
						f.identity.setLive(4242, identityToken(999))
					case "unknown":
						f.identity.setUnknown(4242, process.ReasonPermissionDenied)
					}
				}
				return err
			}, time.Second)
			result, err := a.Stop(context.Background(), f.plan, f.client)
			reason := "main-exit-unconfirmed"
			if state == "unknown" {
				reason = "main-identity-changed"
			}
			assertStopFailClosed(t, f, result, err, reason)
			if len(f.runner.callsSnapshot()) != 0 {
				t.Fatal("must not hand an unproven main PID to w2 stop")
			}
		})
	}
}
