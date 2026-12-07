package observers

import (
	"context"
	"os"
	"testing"
	"time"

	"w2x/internal/process"
)

// retrySelfIdentity 模拟 ready 前注册时的平台身份抖动。
type retrySelfIdentity struct {
	process.Identity
	calls int
}

func (f *retrySelfIdentity) Observe(int) process.Observation {
	f.calls++
	if f.calls == 1 {
		return process.Unknown(process.ReasonTimeout)
	}
	return process.Live(testStartID, process.PrecisionTick)
}

func TestRegisterRetriesOwnIdentityBeforePublishing(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := "retry-success"
		if cancelled {
			name = "cancelled"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if cancelled {
				cancel()
			}
			paths := testPaths(t)
			identity := &retrySelfIdentity{}
			writer, err := Register(Options{
				Paths: paths, State: &fakeStates{state: runningState(testIncarnation)},
				Identity: identity, IdentityContext: ctx,
				IdentityWait: func(context.Context, time.Duration) bool { return true },
				PID:          testPID, SessionID: testSessionID, Incarnation: testIncarnation,
				Command: CommandTrafficWait, ObservationID: testObservationID,
				WriteInterval: time.Hour, SelfMetrics: func() Self { return Self{} },
			})
			target, pathErr := paths.ObserversFile(testSessionID, testObservationID)
			if pathErr != nil {
				t.Fatal(pathErr)
			}
			if cancelled {
				if err != context.Canceled || writer != nil || identity.calls != 0 {
					t.Fatalf("writer=%v err=%v calls=%d", writer, err, identity.calls)
				}
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					t.Fatalf("unexpected published file: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
			}()
			if identity.calls != 2 || readState(t, target).Process.ProcessStartID != testStartID {
				t.Fatalf("calls=%d", identity.calls)
			}
		})
	}
}
