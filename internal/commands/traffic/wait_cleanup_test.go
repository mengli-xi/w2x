package traffic

import (
	"context"
	"errors"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/traffic/observe"
)

// TestWaitReleasesPreparedResourcesOnce 验证准备阶段与框架之间只有一次资源所有权转移。
// 假 Close 不做幂等去重，因此能发现正常路径重复关闭、未进入 Run 时没有关闭两类错误。
func TestWaitReleasesPreparedResourcesOnce(t *testing.T) {
	for _, name := range []string{"start failure", "ready failure", "matched", "timeout", "cancelled", "observation failure", "registration failure", "phase failure", "invalid ready", "run panic"} {
		t.Run(name, func(t *testing.T) {
			observation := &fakeWaitObservation{ready: fixtureWaitReady()}
			writer := &fakeWaitObserver{}
			registered := false
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wantCode := protocol.ExitFailure
			wantRun := false
			switch name {
			case "matched":
				observation.events = []observe.Event{waitSummaryEvent(observe.SummaryMatched)}
				wantCode, wantRun = protocol.ExitOK, true
			case "timeout":
				observation.events = []observe.Event{waitSummaryEvent(observe.SummaryTimeout)}
				wantCode, wantRun = protocol.ExitOK, true
			case "cancelled":
				observation.blockUntilCancel = true
				observation.started = make(chan struct{})
				go func() { <-observation.started; cancel() }()
				wantRun = true
			case "observation failure":
				observation.events = []observe.Event{waitFailureEvent(observe.CodeTargetLost, observe.Stats{})}
				wantRun = true
			case "phase failure":
				writer.phaseErr = errors.New("write failed")
			case "invalid ready":
				observation.ready.Mode = "invalid"
			case "run panic":
				wantRun = true
			}
			ran := false
			observation.onRun = func() {
				ran = true
				if name == "run panic" {
					panic("test observation failed")
				}
			}
			spec := waitSpecFor(&fakeWaitEntry{observation: observation},
				func(context.Context, string, string, string) (Observer, error) {
					if name == "registration failure" {
						return nil, errors.New("registration failed")
					}
					registered = true
					return writer, nil
				}, time.Hour)
			args := []string{"traffic", "wait", "example.test"}
			var r result
			switch name {
			case "start failure":
				r = runFailingStdout(t, ctx, spec, args...)
			case "ready failure":
				// text 的 start 不写字节，第一次失败发生在 ready；仍须释放尚未 Run 的观察。
				r = runFailingStdout(t, ctx, spec, append(args, "--format", "text")...)
			default:
				r = run(t, ctx, spec, args...)
			}
			if r.code != wantCode || ran != wantRun {
				t.Fatalf("result=%+v, ran=%v, want code=%d ran=%v", r, ran, wantCode, wantRun)
			}
			if observation.closed != 1 {
				t.Fatalf("observation close calls = %d, want 1", observation.closed)
			}
			wantCloses := 0
			if registered {
				wantCloses = 1
			}
			if _, _, closed := writer.snapshot(); closed != wantCloses {
				t.Fatalf("observer close calls = %d, want %d", closed, wantCloses)
			}
		})
	}
}

// countingWaitObserver 同时保留真实文件语义与 Close 调用次数。
type countingWaitObserver struct {
	Observer
	closed int
}

// Close 记录调用，不依赖底层 Writer 的幂等去重。
func (w *countingWaitObserver) Close() error {
	w.closed++
	return w.Observer.Close()
}

// waitCountedRegistrar 给真实写入端加调用计数，验证文件删除不是依赖重复 Close 达成的。
func waitCountedRegistrar(t *testing.T, paths storage.Paths) (ObserverRegistrar, *countingWaitObserver) {
	t.Helper()
	registrar := waitRealRegistrar(t, paths)
	writer := &countingWaitObserver{}
	return func(ctx context.Context, sessionID, incarnation, observationID string) (Observer, error) {
		underlying, err := registrar(ctx, sessionID, incarnation, observationID)
		if err != nil {
			return nil, err
		}
		writer.Observer = underlying
		return writer, nil
	}, writer
}
