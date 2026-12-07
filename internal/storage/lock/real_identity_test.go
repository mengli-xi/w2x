//go:build unix

package lock

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/storage"
	"w2x/internal/testutil/processenv"
)

// requireRealProcessIdentity 独立检查当前平台的内核数据，不把生产解析失败折算成环境 skip。
func requireRealProcessIdentity(t *testing.T) {
	t.Helper()
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform process data is unavailable in this environment: %v", err)
	}
}

// TestRealIdentityBusyAndReclaim 用真实平台 adapter 验证“活进程 busy / 退出后回收”的完整链路。
func TestRealIdentityBusyAndReclaim(t *testing.T) {
	requireRealProcessIdentity(t)
	cmd, stdin := startHelperProcess(t)
	closed := false
	defer func() {
		if !closed {
			_ = stdin.Close()
			_ = cmd.Wait()
		}
	}()

	identity := process.New(process.Options{})
	observation := identity.Observe(cmd.Process.Pid)
	if observation.Status != process.StatusLive {
		t.Fatalf("helper observation = %+v", observation)
	}
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	writeLockFixture(t, paths, resource,
		fixtureOwner(resource, cmd.Process.Pid, observation.ProcessStartID, operationID1), time.Time{})

	locker, err := New(Options{
		Paths:    paths,
		Clock:    fixedClock{now: lockBaseTime},
		Identity: identity,
		PID:      os.Getpid(),
		// 该用例断言一次获取的即时结果（活 owner → busy），不等待。
		WaitBudget: -1,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	_, err = locker.Acquire(resource, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_OWNER" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}

	// 子进程退出后，同一份 owner 必须被真实 observation 判为 missing 并回收。
	if err := stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	_ = cmd.Wait()
	closed = true

	handle, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	if err != nil {
		t.Fatalf("reclaim after helper exit: %v", err)
	}
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
	lockDir := lockPathOf(t, paths, resource)
	if _, statErr := os.Stat(filepath.Join(lockDir, storage.LockOwnerFileName())); !os.IsNotExist(statErr) {
		t.Fatalf("lock dir survived release: %v", statErr)
	}
}
