package killstore

import (
	"context"
	"errors"
	"os"
	"testing"

	"w2x/internal/process"
)

// retryClaimIdentity 在每次实际采集前模拟一次 io-failed，涵盖自身 claim 与旧 claim 的 stale 判断。
type retryClaimIdentity struct {
	process.Identity
	calls map[int]int
}

func (f *retryClaimIdentity) Observe(pid int) process.Observation {
	f.calls[pid]++
	if f.calls[pid]%2 == 1 {
		return process.Unknown(process.ReasonIOFailed)
	}
	return f.Identity.Observe(pid)
}

func TestReserveRetriesClaimIdentity(t *testing.T) {
	f := newStoreFixture(t, 0)
	identity := &retryClaimIdentity{Identity: f.identity, calls: map[int]int{}}
	f.store.identity = identity
	input := reserveInput(t, "10000000-0000-4000-8000-000000000001", "retry-claim")
	first, err := f.store.Reserve(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if identity.calls[4242] != 2 || first.Receipt.Claim == nil {
		t.Fatalf("reads=%v receipt=%+v", identity.calls, first.Receipt)
	}
	// 新 claimant 已 live，旧 claimant missing 时才允许接管；重读不能把 unknown 直接当 stale。
	f.identity.remove(4242)
	f.identity.setLive(4343, 4343)
	f.store.pid = 4343
	input = reserveInput(t, input.SessionID, "retry-claim")
	second, err := f.store.Reserve(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if identity.calls[4242] != 4 || identity.calls[4343] != 2 || second.Receipt.Claim.PID != 4343 {
		t.Fatalf("reads=%v receipt=%+v", identity.calls, second.Receipt)
	}
}

func TestReserveCancelledIdentityDoesNotPublishClaim(t *testing.T) {
	f := newStoreFixture(t, 0)
	identity := &retryClaimIdentity{Identity: f.identity, calls: map[int]int{}}
	f.store.identity = identity
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.store.Reserve(ctx, reserveInput(t, "10000000-0000-4000-8000-000000000001", "cancel-claim"))
	if !errors.Is(err, context.Canceled) || len(identity.calls) != 0 {
		t.Fatalf("err=%v reads=%v", err, identity.calls)
	}
	path, pathErr := f.store.FilePath()
	if pathErr != nil {
		t.Fatal(pathErr)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected claim file: %v", err)
	}
}
