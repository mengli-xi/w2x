package proc

import (
	"context"
	"syscall"
	"testing"
	"time"

	"w2x/internal/process"
)

// flakyBirth 在每次真实读取之前注入一次暂时失败，覆盖证明、signal 前复核与退出确认。
type flakyBirth struct {
	process.Identity
	calls     map[int]int
	reason    process.UnknownReason
	exhaust   bool
	firstLive bool
}

func (f *flakyBirth) Observe(pid int) process.Observation {
	f.calls[pid]++
	if f.firstLive && f.calls[pid] == 1 {
		return f.Identity.Observe(pid)
	}
	if f.exhaust || f.calls[pid]%2 == 1 {
		return process.Unknown(f.reason)
	}
	return f.Identity.Observe(pid)
}

func TestProveOwnershipRetriesBirthReads(t *testing.T) {
	for _, reason := range []process.UnknownReason{process.ReasonTimeout, process.ReasonIOFailed} {
		t.Run(string(reason), func(t *testing.T) {
			p, identity, _, client := newOwnershipFixture(t)
			flaky := &flakyBirth{Identity: identity, calls: map[int]int{}, reason: reason}
			adapter := newProveAdapter(identity)
			adapter.identity = flaky
			owned, failure := adapter.ProveOwnership(context.Background(), p, client)
			if failure != nil || owned.MainPID != 4242 || flaky.calls[4242] != 4 {
				t.Fatalf("owned=%+v failure=%+v calls=%v", owned, failure, flaky.calls)
			}
		})
	}
}

func TestProveOwnershipExhaustedBirthReadFailsClosed(t *testing.T) {
	p, identity, _, client := newOwnershipFixture(t)
	flaky := &flakyBirth{Identity: identity, calls: map[int]int{}, reason: process.ReasonTimeout, exhaust: true}
	adapter := newProveAdapter(identity)
	adapter.identity = flaky
	_, failure := adapter.ProveOwnership(context.Background(), p, client)
	if failure == nil || failure.Reason != "METADATA_PID_IDENTITY_UNKNOWN" || failure.Transient || flaky.calls[4242] != 3 {
		t.Fatalf("failure=%+v calls=%v", failure, flaky.calls)
	}
}

func TestStopBirthRetriesDoNotRepeatSignals(t *testing.T) {
	fixture := newStopFixture(t)
	rows := []ProcessRow{{PID: 4242, PPID: 1}, {PID: fixture.childPID, PPID: 4242}}
	adapter := fixture.adapter(rows, true, time.Second)
	adapter.sleep = func(context.Context, time.Duration) bool { return true }

	flaky := &flakyBirth{Identity: fixture.identity, calls: map[int]int{}, reason: process.ReasonTimeout}
	adapter.identity = flaky
	result, err := adapter.Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil || !result.Complete {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	counts := map[signalEvent]int{}
	for _, event := range fixture.events {
		counts[event]++
	}
	for _, event := range []signalEvent{{pid: fixture.childPID, signal: syscall.SIGTERM}} {
		if counts[event] != 1 {
			t.Fatalf("events=%+v want once %+v", fixture.events, event)
		}
	}
	if len(fixture.events) != 1 || len(fixture.runner.callsSnapshot()) != 1 || flaky.calls[4242] < 6 || flaky.calls[fixture.childPID] < 4 {
		t.Fatalf("events=%v commands=%v reads=%v", fixture.events, fixture.runner.callsSnapshot(), flaky.calls)
	}
}

func TestStopExhaustedBirthReadDoesNotSignal(t *testing.T) {
	fixture := newStopFixture(t)
	adapter := fixture.adapter([]ProcessRow{{PID: 4242, PPID: 1}}, true, time.Second)
	adapter.sleep = func(context.Context, time.Duration) bool { return true }
	flaky := &flakyBirth{Identity: fixture.identity, calls: map[int]int{}, reason: process.ReasonTimeout, exhaust: true}
	adapter.identity = flaky
	result, err := adapter.Stop(context.Background(), fixture.plan, fixture.client)
	assertStopFailClosed(t, fixture, result, err, "OWNERSHIP_UNPROVEN")
	if len(fixture.events) != 0 || len(fixture.runner.callsSnapshot()) != 0 || flaky.calls[4242] != 3 {
		t.Fatalf("events=%v reads=%v", fixture.events, flaky.calls)
	}
}

func TestWaitForExitRetrySharesExitDeadline(t *testing.T) {
	identity := newFakeIdentity()
	identity.setUnknown(4242, process.ReasonTimeout)
	now := time.Now()
	waits := 0
	adapter := New(Options{Identity: identity, ExitTimeout: time.Second, Now: func() time.Time { return now }, Sleep: func(_ context.Context, d time.Duration) bool { waits++; now = now.Add(d); return true }})
	gone, reason := adapter.waitForExit(context.Background(), 4242, identityToken(100))
	if gone || reason != "main-exit-unconfirmed" || waits > 10 {
		t.Fatalf("gone=%v reason=%s waits=%d", gone, reason, waits)
	}
}

// TestProveOwnershipFinalAPIPIDUnknown 保留 API_PID_NOT_LIVE 对 missing/unknown 的既有汇总语义。
func TestProveOwnershipFinalAPIPIDUnknown(t *testing.T) {
	p, identity, _, client := newOwnershipFixture(t)
	flaky := &flakyBirth{Identity: identity, calls: map[int]int{}, reason: process.ReasonTimeout, exhaust: true, firstLive: true}
	adapter := newProveAdapter(identity)
	adapter.identity = flaky
	_, failure := adapter.ProveOwnership(context.Background(), p, client)
	if failure == nil || failure.Reason != "API_PID_NOT_LIVE" || failure.Transient || flaky.calls[4242] != 4 {
		t.Fatalf("failure=%+v reads=%v", failure, flaky.calls)
	}
}
