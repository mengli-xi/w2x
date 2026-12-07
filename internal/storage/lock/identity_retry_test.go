package lock

import (
	"context"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/storage"
)

// retryOwnerIdentity 模拟 auto-attach 取锁时自身 birth 读取暂时失败。
type retryOwnerIdentity struct {
	process.Identity
	calls int
}

func (f *retryOwnerIdentity) Observe(pid int) process.Observation {
	f.calls++
	if f.calls == 1 {
		return process.Unknown(process.ReasonTimeout)
	}
	return f.Identity.Observe(pid)
}

func TestAcquireRetriesOwnerIdentityBeforePublishingLock(t *testing.T) {
	identity := &retryOwnerIdentity{Identity: liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})}
	locker, _ := newTestLocker(t, testPaths(t), identity, func(options *Options) {
		options.IdentityWait = func(context.Context, time.Duration) bool { return true }
	})
	handle, err := locker.AcquireContext(context.Background(), storage.SessionLockResource("10000000-0000-4000-8000-000000000001"), OperationSessionStop, "20000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatalf("AcquireContext: %v", err)
	}
	if identity.calls != 2 {
		t.Fatalf("reads=%d", identity.calls)
	}
	if result := locker.Release(handle); !result.Released {
		t.Fatalf("Release: %+v", result)
	}
}
