package proc

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"w2x/internal/process"
)

// scriptedTopology 按调用序号返回不同 snapshot，并可注入“取表之后的副作用”。
//
// stop 会在证明之后、signal 之前重新取一次进程表；fail-closed 用例需要分别控制这两份 snapshot
// （证明用旧事实、复核用新事实），因此不能用固定行的 fakeTopology。
type scriptedTopology struct {
	// snapshots 按调用序号返回；用尽后重复最后一份。
	snapshots [][]ProcessRow
	// onSnapshot 在每次取表之后调用（参数是 0 起的调用序号），用于在证明与复核之间改变进程事实。
	onSnapshot func(call int)
	calls      int
}

// Snapshot 实现 Topology。
func (s *scriptedTopology) Snapshot(context.Context) ([]ProcessRow, error) {
	call := s.calls
	s.calls++
	var rows []ProcessRow
	switch {
	case len(s.snapshots) == 0:
	case call < len(s.snapshots):
		rows = append([]ProcessRow(nil), s.snapshots[call]...)
	default:
		rows = append([]ProcessRow(nil), s.snapshots[len(s.snapshots)-1]...)
	}
	if s.onSnapshot != nil {
		s.onSnapshot(call)
	}
	return rows, nil
}

// assertStopFailClosed 断言一次 stop 因无法确认清理完成而保留现场。
func assertStopFailClosed(t *testing.T, f *stopFixture, result StopResult, err error, reason string) {
	t.Helper()
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Complete {
		t.Fatalf("result = %+v, want Complete=false", result)
	}
	found := false
	for _, residual := range result.Residuals {
		if residual.Reason == reason {
			found = true
		}
	}
	if !found {
		t.Fatalf("residuals = %+v, want reason %q", result.Residuals, reason)
	}
	// metadata 是恢复证据：无法证明清理完成时不得删除。
	if _, statErr := os.Lstat(f.plan.MetadataFile); statErr != nil {
		t.Fatalf("metadata must be retained on an incomplete stop: %v", statErr)
	}
}

// TestStopFailClosedResiduals 覆盖 stop 的 fail-closed 分支。
//
// 每个用例都断言：Complete=false、保留精确 residual、不删除 metadata。任何一步无法确认清理完成
// 都不能被当成成功。
func TestStopFailClosedResiduals(t *testing.T) {
	t.Run("signal-failed", func(t *testing.T) {
		fixture := newStopFixture(t)
		rows := []ProcessRow{
			{PID: 4242, PPID: 1},
			{PID: fixture.childPID, PPID: 4242},
		}
		adapter := fixture.adapterWithTopology(fakeTopology{rows: rows}, func(pid int, signal syscall.Signal) error {
			fixture.events = append(fixture.events, signalEvent{pid: pid, signal: signal})
			// 只让子孙 SIGTERM 失败。
			if signal != syscall.SIGTERM {
				return nil
			}
			return errors.New("operation not permitted")
		}, time.Second)
		result, err := adapter.Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "signal-failed")
		if len(fixture.runner.callsSnapshot()) != 0 {
			t.Fatalf("w2 stop must not run after a failed signal")
		}
	})

	t.Run("stop-command-unavailable", func(t *testing.T) {
		fixture := newStopFixture(t)
		fixture.runner.err = errors.New("node executable is missing")
		// 命令失败时它可能已经删掉了部分 artifact；本断言只检查 stop 自己不会在无法确认清理完成时
		// 继续删除 metadata，因此让 fake 命令保持现场。
		fixture.runner.onRun = func(Command) {}
		rows := []ProcessRow{
			{PID: 4242, PPID: 1},
			{PID: fixture.childPID, PPID: 4242},
		}
		result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "stop-command-unavailable")
	})

	t.Run("main-exit-unconfirmed", func(t *testing.T) {
		fixture := newStopFixture(t)
		// stop 之后主 PID 仍无法判定（不是 missing/reused）：只能报告未确认，不能当成已退出。
		// 命令执行后主进程身份变为 unknown，模拟内核失去证据；metadata 留作恢复证据。
		fixture.runner.onRun = func(Command) {
			fixture.identity.setUnknown(4242, process.ReasonPermissionDenied)
		}
		rows := []ProcessRow{{PID: 4242, PPID: 1}}
		adapter := fixture.adapter(rows, true, 20*time.Millisecond)
		result, err := adapter.Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "main-exit-unconfirmed")
	})

	t.Run("descendant-exit-unconfirmed", func(t *testing.T) {
		fixture := newStopFixture(t)
		rows := []ProcessRow{
			{PID: 4242, PPID: 1},
			{PID: fixture.childPID, PPID: 4242},
		}
		// 主进程正常退出（fake w2 stop 只让主 PID 消失），但子孙身份仍不可判定：不能当作“已退出”。
		fixture.runner.onRun = func(Command) {
			*fixture.active = false
			fixture.identity.remove(4242)
		}
		adapter := fixture.adapterWithTopology(fakeTopology{rows: rows}, func(pid int, signal syscall.Signal) error {
			fixture.events = append(fixture.events, signalEvent{pid: pid, signal: signal})
			if signal != syscall.SIGTERM {
				return nil
			}
			fixture.signaled = append(fixture.signaled, pid)
			fixture.identity.setUnknown(pid, process.ReasonPermissionDenied)
			return nil
		}, time.Second)
		result, err := adapter.Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "descendant-exit-unconfirmed")
	})

	t.Run("instance-still-serving", func(t *testing.T) {
		fixture := newStopFixture(t)
		// 主 PID 已消失，但同一 nonce 仍被服务：说明还有同 identity 的部分在运行。
		fixture.runner.onRun = func(Command) {
			fixture.identity.remove(4242)
		}
		rows := []ProcessRow{{PID: 4242, PPID: 1}}
		result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "instance-still-serving")
	})

	// 以下 topology 用例让“证明用”与“signal 前复核用”的两份 snapshot 不同。
	t.Run("root-missing", func(t *testing.T) {
		fixture := newStopFixture(t)
		topology := &scriptedTopology{snapshots: [][]ProcessRow{
			{{PID: 4242, PPID: 1}, {PID: fixture.childPID, PPID: 4242}},
			{{PID: fixture.childPID, PPID: 4242}},
		}}
		result, err := fixture.adapterWithTopology(topology, fixture.signalRecorder(true), time.Second).
			Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "root-missing")
		if len(fixture.signaled) != 0 {
			t.Fatalf("must not signal when the root disappears: %v", fixture.signaled)
		}
	})

	t.Run("root-identity-unknown", func(t *testing.T) {
		fixture := newStopFixture(t)
		rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: fixture.childPID, PPID: 4242}}
		topology := &scriptedTopology{snapshots: [][]ProcessRow{rows, rows}, onSnapshot: func(call int) {
			if call == 1 {
				fixture.identity.setUnknown(4242, process.ReasonPermissionDenied)
			}
		}}
		result, err := fixture.adapterWithTopology(topology, fixture.signalRecorder(true), time.Second).
			Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "root-identity-unknown")
		if len(fixture.signaled) != 0 {
			t.Fatalf("must not signal when the root identity is unknown: %v", fixture.signaled)
		}
	})

	t.Run("parent-changed", func(t *testing.T) {
		fixture := newStopFixture(t)
		topology := &scriptedTopology{snapshots: [][]ProcessRow{
			{{PID: 4242, PPID: 1}, {PID: fixture.childPID, PPID: 4242}},
			{{PID: 4242, PPID: 1}, {PID: fixture.childPID, PPID: 1}},
		}}
		result, err := fixture.adapterWithTopology(topology, fixture.signalRecorder(true), time.Second).
			Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "parent-changed")
		if len(fixture.signaled) != 0 {
			t.Fatalf("must not signal after the parent changed: %v", fixture.signaled)
		}
	})

	t.Run("ancestor-missing", func(t *testing.T) {
		fixture := newStopFixture(t)
		midPID := fixture.childPID
		leafPID := fixture.childPID + 1
		fixture.identity.setLive(midPID, identityToken(300))
		fixture.identity.setLive(leafPID, identityToken(400))
		topology := &scriptedTopology{snapshots: [][]ProcessRow{
			{{PID: 4242, PPID: 1}, {PID: midPID, PPID: 4242}, {PID: leafPID, PPID: midPID}},
			{{PID: 4242, PPID: 1}, {PID: leafPID, PPID: midPID}},
		}}
		result, err := fixture.adapterWithTopology(topology, fixture.signalRecorder(true), time.Second).
			Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "ancestor-missing")
		if len(fixture.signaled) != 0 {
			t.Fatalf("must not signal when an ancestor disappeared: %v", fixture.signaled)
		}
	})

	t.Run("ancestor-reused", func(t *testing.T) {
		fixture := newStopFixture(t)
		midPID := fixture.childPID
		leafPID := fixture.childPID + 1
		fixture.identity.setLive(midPID, identityToken(300))
		fixture.identity.setLive(leafPID, identityToken(400))
		rows := []ProcessRow{
			{PID: 4242, PPID: 1}, {PID: midPID, PPID: 4242}, {PID: leafPID, PPID: midPID},
		}
		topology := &scriptedTopology{snapshots: [][]ProcessRow{rows, rows}, onSnapshot: func(call int) {
			if call == 1 {
				// 同一个 PID 换了 birth token：祖先已经是另一个进程。
				fixture.identity.setLive(midPID, identityToken(900))
			}
		}}
		result, err := fixture.adapterWithTopology(topology, fixture.signalRecorder(true), time.Second).
			Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "ancestor-reused")
	})

	t.Run("ancestor-identity-unknown", func(t *testing.T) {
		fixture := newStopFixture(t)
		midPID := fixture.childPID
		leafPID := fixture.childPID + 1
		fixture.identity.setLive(midPID, identityToken(300))
		fixture.identity.setLive(leafPID, identityToken(400))
		rows := []ProcessRow{
			{PID: 4242, PPID: 1}, {PID: midPID, PPID: 4242}, {PID: leafPID, PPID: midPID},
		}
		topology := &scriptedTopology{snapshots: [][]ProcessRow{rows, rows}, onSnapshot: func(call int) {
			if call == 1 {
				fixture.identity.setUnknown(midPID, process.ReasonPermissionDenied)
			}
		}}
		result, err := fixture.adapterWithTopology(topology, fixture.signalRecorder(true), time.Second).
			Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "ancestor-identity-unknown")
	})

	t.Run("target-reused", func(t *testing.T) {
		fixture := newStopFixture(t)
		rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: fixture.childPID, PPID: 4242}}
		topology := &scriptedTopology{snapshots: [][]ProcessRow{rows, rows}, onSnapshot: func(call int) {
			if call == 1 {
				// 目标 PID 已被复用：signal 会打到别人的进程。
				fixture.identity.setLive(fixture.childPID, identityToken(900))
			}
		}}
		result, err := fixture.adapterWithTopology(topology, fixture.signalRecorder(true), time.Second).
			Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "target-reused")
		if len(fixture.signaled) != 0 {
			t.Fatalf("must not signal a reused PID: %v", fixture.signaled)
		}
	})

	t.Run("target-identity-unknown", func(t *testing.T) {
		fixture := newStopFixture(t)
		fixture.identity.setUnknown(fixture.childPID, process.ReasonPermissionDenied)
		rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: fixture.childPID, PPID: 4242}}
		result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "target-identity-unknown")
	})

	t.Run("lineage-limit-exceeded", func(t *testing.T) {
		fixture := newStopFixture(t)
		// 构造超过 maxLineageDepth 的 parent chain：无法在有限步内回溯到 root。
		rows := []ProcessRow{{PID: 4242, PPID: 1}}
		parent := 4242
		for index := 0; index < maxLineageDepth+4; index++ {
			pid := fixture.childPID + index
			fixture.identity.setLive(pid, identityToken(1000+index))
			rows = append(rows, ProcessRow{PID: pid, PPID: parent})
			parent = pid
		}
		result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
		assertStopFailClosed(t, fixture, result, err, "lineage-limit-exceeded")
		if len(fixture.signaled) != 0 {
			t.Fatalf("must not signal an unbounded lineage: %v", fixture.signaled)
		}
	})
}

// signalRecorder 记录 signal，并在 SIGTERM 成功后标记子孙退出。
//
// 只让 SIGTERM 改变子孙身份证据；其它 signal 单独记录以捕获意外信号。
func (f *stopFixture) signalRecorder(markChildDead bool) func(int, syscall.Signal) error {
	return func(pid int, signal syscall.Signal) error {
		f.events = append(f.events, signalEvent{pid: pid, signal: signal})
		if signal != syscall.SIGTERM {
			return nil
		}
		f.signaled = append(f.signaled, pid)
		if markChildDead {
			f.identity.remove(pid)
		}
		return nil
	}
}
