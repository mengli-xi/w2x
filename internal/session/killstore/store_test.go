package killstore

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// testClock 是可推进的测试时钟。
type testClock struct {
	mu   sync.Mutex
	next time.Time
}

// Now 返回当前测试时间。
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.next
}

// advance 推进时间。
func (c *testClock) advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next = c.next.Add(duration)
}

// testLocks 是内存锁端口。
type testLocks struct {
	mu    sync.Mutex
	count int
}

// Acquire 总是成功，避免单测依赖真实进程身份。
func (l *testLocks) Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count++
	return &lock.Handle{
		Resource: resource, Operation: operation, OperationID: operationID,
		OwnerToken: fmt.Sprintf("60000000-0000-4000-8000-%012d", l.count),
	}, nil
}

// AssertOwned 总是成功。
func (l *testLocks) AssertOwned(*lock.Handle) error { return nil }

// Release 总是成功。
func (l *testLocks) Release(*lock.Handle) lock.ReleaseResult {
	return lock.ReleaseResult{Released: true}
}

// testIdentity 是可控的进程身份端口。
type testIdentity struct {
	mu      sync.Mutex
	live    map[int]string
	unknown map[int]process.UnknownReason
}

// newTestIdentity 构造空身份表。
func newTestIdentity() *testIdentity {
	return &testIdentity{live: map[int]string{}, unknown: map[int]process.UnknownReason{}}
}

// setLive 设置 live PID。
func (i *testIdentity) setLive(pid int, tick int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.live[pid] = fmt.Sprintf("linux-proc-v1:11111111-1111-1111-1111-111111111111:%d", tick)
	delete(i.unknown, pid)
}

// remove 标记 PID 消失。
func (i *testIdentity) remove(pid int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.live, pid)
	delete(i.unknown, pid)
}

// setUnknown 标记身份未知。
func (i *testIdentity) setUnknown(pid int, reason process.UnknownReason) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.live, pid)
	i.unknown[pid] = reason
}

// Observe 实现 process.Identity。
func (i *testIdentity) Observe(pid int) process.Observation {
	i.mu.Lock()
	defer i.mu.Unlock()
	if reason, ok := i.unknown[pid]; ok {
		return process.Unknown(reason)
	}
	if token, ok := i.live[pid]; ok {
		return process.Live(token, process.PrecisionTick)
	}
	return process.Missing()
}

// Compare 实现 process.Identity。
func (i *testIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	switch observation.Status {
	case process.StatusMissing:
		return process.Comparison{Status: process.ComparisonMissing}
	case process.StatusLive:
	default:
		return process.Comparison{Status: process.ComparisonUnknown, Reason: observation.Reason}
	}
	if expected == observation.ProcessStartID {
		return process.Comparison{Status: process.ComparisonSame}
	}
	return process.Comparison{Status: process.ComparisonReused}
}

// storeFixture 是一套隔离的账本环境。
type storeFixture struct {
	t        *testing.T
	paths    storage.Paths
	locks    *testLocks
	identity *testIdentity
	clock    *testClock
	store    *Store
	home     string
}

// newStoreFixture 构造账本环境。
func newStoreFixture(t *testing.T, limit int) *storeFixture {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "w2x-store-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("NewPaths: %v", err)
	}
	identity := newTestIdentity()
	identity.setLive(4242, 4242)
	clock := &testClock{next: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)}
	store, err := NewStore(Options{
		Paths: paths, Locks: &testLocks{}, Clock: clock, Identity: identity, PID: 4242,
		MaxStoreBytes: limit, IdentityWait: func(context.Context, time.Duration) bool { return true },
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return &storeFixture{
		t: t, paths: paths, locks: &testLocks{}, identity: identity, clock: clock,
		store: store, home: home,
	}
}

// reserveInput 构造一次预留输入。
func reserveInput(t *testing.T, sessionID, name string) ReserveInput {
	t.Helper()
	operationID, err := testUUID()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}
	claimToken, err := testUUID()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}
	receiptID, err := testUUID()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}
	digest := "b1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184"
	lifecycle := "running"
	return ReserveInput{
		OperationID: operationID, ReceiptID: receiptID, SessionID: sessionID, SessionName: name,
		Target: Target{Kind: TargetAllocated}, PreviousLifecycle: &lifecycle,
		StateDigest: &digest, ClaimToken: claimToken,
	}
}

// testUUID 用 counter 生成合法 UUID v4（测试内唯一即可）。
var uuidCounter struct {
	mu sync.Mutex
	n  int
}

// testUUID 返回确定性 UUID v4。
func testUUID() (string, error) {
	uuidCounter.mu.Lock()
	defer uuidCounter.mu.Unlock()
	uuidCounter.n++
	return fmt.Sprintf("70000000-0000-4000-8000-%012d", uuidCounter.n), nil
}

// TestReservePreparedCapacity 覆盖 prepared-capacity 的 claim 与文件权限。
func TestReservePreparedCapacity(t *testing.T) {
	f := newStoreFixture(t, 0)
	sessionID, _ := testUUID()
	reservation, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "alpha"))
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if reservation.Kind != ReserveKindNew {
		t.Fatalf("kind = %s", reservation.Kind)
	}
	if reservation.Receipt.Phase != PhasePreparedCapacity || reservation.Receipt.Claim == nil {
		t.Fatalf("receipt = %+v", reservation.Receipt)
	}
	if reservation.Receipt.Claim.PID != 4242 || reservation.Receipt.Claim.ProcessStartID == "" {
		t.Fatalf("claim = %+v", reservation.Receipt.Claim)
	}
	path, err := f.store.FilePath()
	if err != nil {
		t.Fatalf("FilePath: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}

// TestCapacityRejectsReservation 覆盖容量不足时不写账本。
func TestCapacityRejectsReservation(t *testing.T) {
	f := newStoreFixture(t, 400)
	sessionID, _ := testUUID()
	_, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "beta"))
	if err == nil {
		t.Fatalf("expected capacity error")
	}
	pe := protocol.FromError(err)
	if pe.Code != CodeCapacity {
		t.Fatalf("code = %s", pe.Code)
	}
	if _, statErr := os.Stat(mustPath(f)); !os.IsNotExist(statErr) {
		t.Fatalf("capacity failure must not write the ledger: %v", statErr)
	}
}

// mustPath 返回账本路径。
func mustPath(f *storeFixture) string {
	path, err := f.store.FilePath()
	if err != nil {
		f.t.Fatalf("FilePath: %v", err)
	}
	return path
}

// TestClaimBusyAndStaleAdoption 覆盖 live claim 拒绝与 stale claim 接管。
func TestClaimBusyAndStaleAdoption(t *testing.T) {
	t.Run("live-claim-is-busy", func(t *testing.T) {
		f := newStoreFixture(t, 0)
		sessionID, _ := testUUID()
		if _, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "gamma")); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		// 第二个 claimant：同一个 PID 与 birth token，仍然视为 live → SESSION_BUSY。
		_, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "gamma"))
		if pe := protocol.FromError(err); pe.Code != CodeBusy {
			t.Fatalf("code = %s", pe.Code)
		}
	})
	t.Run("stale-claim-is-adopted", func(t *testing.T) {
		f := newStoreFixture(t, 0)
		sessionID, _ := testUUID()
		first, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "delta"))
		if err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		// claimant 进程消失：下一次 kill 可以接管同一条回执（换成自己的 operation/claim）。
		f.identity.remove(4242)
		f.identity.setLive(5252, 5252)
		f.store.pid = 5252
		input := reserveInput(t, sessionID, "delta")
		second, err := f.store.Reserve(context.Background(), input)
		if err != nil {
			t.Fatalf("Reserve(adopt): %v", err)
		}
		if second.Kind != ReserveKindAdopted {
			t.Fatalf("kind = %s", second.Kind)
		}
		if second.Receipt.OperationID != input.OperationID {
			t.Fatalf("operation = %s, want adopted operation %s", second.Receipt.OperationID, input.OperationID)
		}
		if second.Receipt.ReceiptID != first.Receipt.ReceiptID {
			t.Fatalf("receipt identity must be reused")
		}
	})
	t.Run("unknown-claim-is-busy", func(t *testing.T) {
		f := newStoreFixture(t, 0)
		sessionID, _ := testUUID()
		if _, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "epsilon")); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		// 另一个进程尝试接管：claimant 的身份不可判定 → 不抢占。
		f.identity.setLive(5252, 5252)
		f.store.pid = 5252
		f.identity.setUnknown(4242, process.ReasonTimeout)
		_, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "epsilon"))
		if pe := protocol.FromError(err); pe.Code != CodeBusy {
			t.Fatalf("code = %s", pe.Code)
		}
	})
}

// TestEvictionOrder 覆盖 30 天、同名 20 条与不可淘汰状态。
func TestEvictionOrder(t *testing.T) {
	f := newStoreFixture(t, 0)
	completed := func(sessionID, name string, finalize bool) {
		t.Helper()
		input := reserveInput(t, sessionID, name)
		if _, err := f.store.Reserve(context.Background(), input); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if _, err := f.store.Mutate(sessionID, input.OperationID, func(receipt *Receipt) error {
			receipt.Phase = PhaseCompleted
			stamp := session.FormatTimestamp(f.clock.Now())
			receipt.DeletedAt = &stamp
			receipt.NameMappingFinalized = finalize
			return nil
		}); err != nil {
			t.Fatalf("Mutate: %v", err)
		}
	}
	// 老 completed：30 天后应被淘汰。
	oldID, _ := testUUID()
	completed(oldID, "old", true)
	f.clock.advance(31 * 24 * time.Hour)
	// 未完成回执：即使超过 30 天也不能淘汰。
	pendingID, _ := testUUID()
	if _, err := f.store.Reserve(context.Background(), reserveInput(t, pendingID, "pending")); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// completed 但 name mapping 未收尾：同样不可淘汰。
	unfinalizedID, _ := testUUID()
	completed(unfinalizedID, "unfinalized", false)
	// 触发一次 cleanup（新的 reserve 会顺带淘汰）。
	freshID, _ := testUUID()
	if _, err := f.store.Reserve(context.Background(), reserveInput(t, freshID, "fresh")); err != nil {
		t.Fatalf("Reserve(fresh): %v", err)
	}
	if receipt, err := f.store.Lookup(oldID); err != nil || receipt != nil {
		t.Fatalf("expired completed receipt must be gone: %+v (%v)", receipt, err)
	}
	if receipt, _ := f.store.Lookup(pendingID); receipt == nil {
		t.Fatalf("in-progress receipt must be kept")
	}
	if receipt, _ := f.store.Lookup(unfinalizedID); receipt == nil {
		t.Fatalf("completed/nameMappingFinalized=false receipt must be kept")
	}
	if receipt, _ := f.store.Lookup(freshID); receipt == nil {
		t.Fatalf("fresh receipt must exist")
	}
}

// TestEvictPerNameLimit 覆盖同名最多保留 20 条。
func TestEvictPerNameLimit(t *testing.T) {
	f := newStoreFixture(t, 0)
	ids := []string{}
	for index := 0; index < MaxReceiptsPerName+3; index++ {
		sessionID, _ := testUUID()
		ids = append(ids, sessionID)
		input := reserveInput(t, sessionID, "shared-name")
		if _, err := f.store.Reserve(context.Background(), input); err != nil {
			t.Fatalf("Reserve(%d): %v", index, err)
		}
		if _, err := f.store.Mutate(sessionID, input.OperationID, func(receipt *Receipt) error {
			receipt.Phase = PhaseCompleted
			stamp := session.FormatTimestamp(f.clock.Now())
			receipt.DeletedAt = &stamp
			receipt.NameMappingFinalized = true
			return nil
		}); err != nil {
			t.Fatalf("Mutate: %v", err)
		}
		f.clock.advance(time.Minute)
	}
	// 触发一次 cleanup。
	freshID, _ := testUUID()
	if _, err := f.store.Reserve(context.Background(), reserveInput(t, freshID, "another-name")); err != nil {
		t.Fatalf("Reserve(fresh): %v", err)
	}
	kept := 0
	for _, sessionID := range ids {
		if receipt, _ := f.store.Lookup(sessionID); receipt != nil {
			kept++
		}
	}
	if kept > MaxReceiptsPerName {
		t.Fatalf("same-name receipts = %d, want <= %d", kept, MaxReceiptsPerName)
	}
	if kept == 0 {
		t.Fatalf("per-name eviction must not delete everything")
	}
}

// TestLookupHidesExpiredWithoutRewriting 覆盖只读 lookup 隐藏过期回执但不改文件。
func TestLookupHidesExpiredWithoutRewriting(t *testing.T) {
	f := newStoreFixture(t, 0)
	sessionID, _ := testUUID()
	input := reserveInput(t, sessionID, "hide")
	if _, err := f.store.Reserve(context.Background(), input); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if _, err := f.store.Mutate(sessionID, input.OperationID, func(receipt *Receipt) error {
		receipt.Phase = PhaseCompleted
		stamp := session.FormatTimestamp(f.clock.Now())
		receipt.DeletedAt = &stamp
		receipt.NameMappingFinalized = true
		return nil
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	before, err := os.ReadFile(mustPath(f))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	f.clock.advance(31 * 24 * time.Hour)
	receipt, err := f.store.Lookup(sessionID)
	if err != nil || receipt != nil {
		t.Fatalf("lookup must hide expired receipt: %+v (%v)", receipt, err)
	}
	after, err := os.ReadFile(mustPath(f))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("read-only lookup must not rewrite the ledger")
	}
}

// TestUnfinishedByName 覆盖同名未完成回执查询（`session new` 使用）。
func TestUnfinishedByName(t *testing.T) {
	f := newStoreFixture(t, 0)
	pendingID, _ := testUUID()
	if _, err := f.store.Reserve(context.Background(), reserveInput(t, pendingID, "kappa")); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	doneID, _ := testUUID()
	doneInput := reserveInput(t, doneID, "kappa")
	if _, err := f.store.Reserve(context.Background(), doneInput); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if _, err := f.store.Mutate(doneID, doneInput.OperationID, func(receipt *Receipt) error {
		receipt.Phase = PhaseCompleted
		stamp := session.FormatTimestamp(f.clock.Now())
		receipt.DeletedAt = &stamp
		receipt.NameMappingFinalized = true
		return nil
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	receipts, err := f.store.UnfinishedReceiptsByName("kappa")
	if err != nil {
		t.Fatalf("UnfinishedReceiptsByName: %v", err)
	}
	if len(receipts) != 1 || receipts[0].SessionID != pendingID {
		t.Fatalf("receipts = %+v", receipts)
	}
	if receipts[0].SessionName != "kappa" {
		t.Fatalf("name = %q", receipts[0].SessionName)
	}
}

// TestCorruptLedgerFailsClosed 覆盖损坏账本返回 SESSION_KILL_RECEIPT_CORRUPT。
func TestCorruptLedgerFailsClosed(t *testing.T) {
	f := newStoreFixture(t, 0)
	if err := f.paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	receiptsRoot := f.paths.ReceiptsRoot()
	if err := storage.EnsurePrivateChildDirectory(receiptsRoot); err != nil {
		t.Fatalf("EnsurePrivateChildDirectory: %v", err)
	}
	if err := os.WriteFile(mustPath(f), []byte(`{"schemaVersion":1,"receipts":[{"sessionId":"nope"}]}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	sessionID, _ := testUUID()
	if _, err := f.store.Lookup(sessionID); protocol.FromError(err).Code != CodeCorrupt {
		t.Fatalf("lookup err = %v", err)
	}
	if _, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "corrupt")); protocol.FromError(err).Code != CodeCorrupt {
		t.Fatalf("reserve err = %v", err)
	}
}

// TestIdempotentRetryCounts 覆盖幂等 retry 只更新计数与时间。
func TestIdempotentRetryCounts(t *testing.T) {
	f := newStoreFixture(t, 0)
	sessionID, _ := testUUID()
	input := reserveInput(t, sessionID, "retry")
	if _, err := f.store.Reserve(context.Background(), input); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	var deletedAt string
	if _, err := f.store.Mutate(sessionID, input.OperationID, func(receipt *Receipt) error {
		receipt.Phase = PhaseCompleted
		stamp := session.FormatTimestamp(f.clock.Now())
		receipt.DeletedAt = &stamp
		receipt.NameMappingFinalized = true
		deletedAt = stamp
		return nil
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	f.clock.advance(time.Hour)
	updated, err := f.store.RecordIdempotentRetry(sessionID, "SESSION_ALREADY_KILLED")
	if err != nil {
		t.Fatalf("RecordIdempotentRetry: %v", err)
	}
	if updated == nil || updated.IdempotentRetryCount != 1 || updated.LastRetriedAt == nil {
		t.Fatalf("updated = %+v", updated)
	}
	if updated.DeletedAt == nil || *updated.DeletedAt != deletedAt {
		t.Fatalf("deletedAt must not change")
	}
	if len(updated.Attempts) != 1 || updated.Attempts[0].OutcomeCode != "SESSION_ALREADY_KILLED" {
		t.Fatalf("attempts = %+v", updated.Attempts)
	}
}

// TestAttemptsAreBounded 覆盖 attempt 摘要上限。
func TestAttemptsAreBounded(t *testing.T) {
	f := newStoreFixture(t, 0)
	sessionID, _ := testUUID()
	input := reserveInput(t, sessionID, "attempts")
	if _, err := f.store.Reserve(context.Background(), input); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	for index := 0; index < MaxAttempts+5; index++ {
		f.clock.advance(time.Second)
		if _, err := f.store.RecordAttempt(sessionID, input.OperationID, "TEST_OUTCOME", nil, nil); err != nil {
			t.Fatalf("RecordAttempt(%d): %v", index, err)
		}
	}
	receipt, err := f.store.Lookup(sessionID)
	if err != nil || receipt == nil {
		t.Fatalf("Lookup: %+v (%v)", receipt, err)
	}
	if len(receipt.Attempts) != MaxAttempts {
		t.Fatalf("attempts = %d, want %d", len(receipt.Attempts), MaxAttempts)
	}
}

// TestCancelOwnPreparedClaim 覆盖只允许取消自己的 prepared claim。
func TestCancelOwnPreparedClaim(t *testing.T) {
	f := newStoreFixture(t, 0)
	sessionID, _ := testUUID()
	input := reserveInput(t, sessionID, "cancel")
	if _, err := f.store.Reserve(context.Background(), input); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := f.store.Cancel(sessionID, input.OperationID, "70000000-0000-4000-8000-999999999999"); protocol.FromError(err).Code != CodeCorrupt {
		t.Fatalf("wrong claim must not cancel: %v", err)
	}
	if err := f.store.Cancel(sessionID, input.OperationID, input.ClaimToken); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if receipt, _ := f.store.Lookup(sessionID); receipt != nil {
		t.Fatalf("cancelled receipt must be gone: %+v", receipt)
	}
}
