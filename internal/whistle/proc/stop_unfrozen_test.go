package proc

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	"w2x/internal/process"
)

// TestStopNeverFreezesMain 锁住成功和失败路径：CLI 被 SIGKILL 也不能留下被 w2x 冻结的主进程。
func TestStopNeverFreezesMain(t *testing.T) {
	for _, commandFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "command-failed"}[commandFails], func(t *testing.T) {
			f := newStopFixture(t)
			if commandFails {
				f.runner.err = errors.New("node unavailable")
				f.runner.onRun = func(Command) {}
			}
			result, err := f.adapter([]ProcessRow{{PID: 4242, PPID: 1}}, true, time.Second).
				Stop(context.Background(), f.plan, f.client)
			if err != nil || result.Complete == commandFails {
				t.Fatalf("Stop = %+v, %v", result, err)
			}
			for _, event := range f.events {
				if event.signal == syscall.SIGSTOP || event.signal == syscall.SIGCONT {
					t.Errorf("must not freeze or resume main: %+v", event)
				}
			}
		})
	}
}

// TestStopDoesNotChaseLateDescendants 只认第一次发现的集合；迟到的 pfork 留给 Whistle 心跳退出。
func TestStopDoesNotChaseLateDescendants(t *testing.T) {
	f := newStopFixture(t)
	topology := &scriptedTopology{snapshots: [][]ProcessRow{
		{{PID: 4242, PPID: 1}},
		{{PID: 4242, PPID: 1}, {PID: f.childPID, PPID: 4242}},
	}}
	result, err := f.adapterWithTopology(topology, f.signalRecorder(true), time.Second).
		Stop(context.Background(), f.plan, f.client)
	if err != nil || !result.Complete || len(result.Signaled) != 0 || topology.calls != 1 {
		t.Fatalf("Stop = %+v, %v; snapshots=%d", result, err, topology.calls)
	}
	if f.identity.Observe(f.childPID).Status != process.StatusLive {
		t.Fatal("late descendant must not be signaled")
	}
}

// TestStopWaitsForSignaledDescendants 覆盖真实入口：SIGTERM 后子孙稍晚退出，不立刻报告 residual。
func TestStopWaitsForSignaledDescendants(t *testing.T) {
	f := newStopFixture(t)
	rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: f.childPID, PPID: 4242}}
	a := f.adapter(rows, false, time.Second)
	wait := a.sleep
	waits := 0
	a.sleep = func(ctx context.Context, d time.Duration) bool {
		waits++
		if *f.active {
			t.Fatal("must invoke w2 stop before waiting for descendants")
		}
		f.identity.remove(f.childPID)
		return wait(ctx, d)
	}
	result, err := a.Stop(context.Background(), f.plan, f.client)
	if err != nil || !result.Complete || waits != 1 || len(f.events) != 1 || f.events[0].signal != syscall.SIGTERM {
		t.Fatalf("Stop=%+v err=%v waits=%d signals=%v", result, err, waits, f.events)
	}
}

// TestStopCancellationDoesNotSignal 在取表边界取消，不能留下冻结信号或继续执行 stop mutation。
func TestStopCancellationDoesNotSignal(t *testing.T) {
	f := newStopFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	topology := &scriptedTopology{snapshots: [][]ProcessRow{{{PID: 4242, PPID: 1}}}, onSnapshot: func(int) { cancel() }}
	result, err := f.adapterWithTopology(topology, f.signalRecorder(true), time.Second).Stop(ctx, f.plan, f.client)
	assertStopFailClosed(t, f, result, err, "root-identity-unknown")
	if len(f.events) != 0 || len(f.runner.callsSnapshot()) != 0 {
		t.Fatalf("signals=%v commands=%v", f.events, f.runner.callsSnapshot())
	}
}

// TestStopRecheckDoesNotAddSignalTargets 复核只保护既定集合，不借复核发现迟到的 pfork。
func TestStopRecheckDoesNotAddSignalTargets(t *testing.T) {
	f := newStopFixture(t)
	latePID := f.childPID + 1
	f.identity.setLive(latePID, identityToken(300))
	rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: f.childPID, PPID: 4242}}
	topology := &scriptedTopology{snapshots: [][]ProcessRow{rows, append(append([]ProcessRow(nil), rows...), ProcessRow{PID: latePID, PPID: 4242})}}
	result, err := f.adapterWithTopology(topology, f.signalRecorder(true), time.Second).Stop(context.Background(), f.plan, f.client)
	if err != nil || !result.Complete || topology.calls != 2 || len(result.Signaled) != 1 || result.Signaled[0] != f.childPID {
		t.Fatalf("Stop=%+v err=%v snapshots=%d", result, err, topology.calls)
	}
	if f.identity.Observe(latePID).Status != process.StatusLive {
		t.Fatal("must not signal late descendant")
	}
}

// TestStopDescendantWaitSharesOneDeadline 多个顽固子孙共用退出窗口，不按 PID 叠加等待。
func TestStopDescendantWaitSharesOneDeadline(t *testing.T) {
	f := newStopFixture(t)
	otherPID := f.childPID + 1
	f.identity.setLive(otherPID, identityToken(300))
	rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: f.childPID, PPID: 4242}, {PID: otherPID, PPID: 4242}}
	a := f.adapter(rows, false, time.Second)
	started := a.now()
	result, err := a.Stop(context.Background(), f.plan, f.client)
	if err != nil || result.Complete || len(result.Residuals) != 2 || a.now().Sub(started) != time.Second {
		t.Fatalf("Stop=%+v err=%v elapsed=%s", result, err, a.now().Sub(started))
	}
	for _, residual := range result.Residuals {
		if residual.Reason != "descendant-still-alive" {
			t.Fatalf("residual=%+v", residual)
		}
	}
}
