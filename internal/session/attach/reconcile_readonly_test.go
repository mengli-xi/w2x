package attach

import (
	"testing"

	"w2x/internal/session/workspace"
	"w2x/internal/storage"
)

// reconcileRegistry 在两次只读检查之间插入 writer，锁内仍读取真实 registry。
type reconcileRegistry struct {
	Registry
	observe func() (workspace.Observation, error)
}

func (r reconcileRegistry) Observe() (workspace.Observation, error) { return r.observe() }

// TestReconcileReadOnlyStable 无 pending 时不发布锁 owner，fresh registry 也不创建目录。
func TestReconcileReadOnlyStable(t *testing.T) {
	h := newHarness(t)
	before := h.locks.count
	coordinator := &Coordinator{deps: h.service.coordinator.deps}
	if recovered, err := coordinator.Reconcile("70000000-0000-4000-8000-000000000099"); err != nil || recovered {
		t.Fatalf("reconcile = %v, %v", recovered, err)
	}
	if h.locks.count != before {
		t.Fatal("stable reconcile acquired a lock")
	}
}

// TestReconcileChangedReadTakesLock 验证变化/读取异常回到写锁，且不沿用只读快照。
func TestReconcileChangedReadTakesLock(t *testing.T) {
	for _, mode := range []string{"pending", "changed", "read-error"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			calls := 0
			deps := h.service.coordinator.deps
			deps.Registry = reconcileRegistry{Registry: deps.Registry, observe: func() (workspace.Observation, error) {
				calls++
				if calls == 2 {
					switch mode {
					case "pending":
						epoch := workspace.MutatingEpoch(1, "70000000-0000-4000-8000-000000000099")
						return workspace.Observation{Epoch: &epoch}, nil
					case "changed":
						epoch := workspace.StableEpoch(2)
						return workspace.Observation{Epoch: &epoch}, nil
					case "read-error":
						return workspace.Observation{}, workspace.RecoveryFailedError("concurrent-read")
					}
				}
				return h.registry.Observe()
			}}
			before := h.locks.count
			coordinator := &Coordinator{deps: deps}
			if recovered, err := coordinator.Reconcile("70000000-0000-4000-8000-000000000099"); err != nil || recovered {
				t.Fatalf("reconcile = %v, %v", recovered, err)
			}
			if h.locks.count != before+1 || calls < 3 {
				t.Fatalf("locks=%d calls=%d", h.locks.count-before, calls)
			}
			if _, held := h.locks.held[lockKey(storage.AttachmentsLockResource())]; held {
				t.Fatal("lock leaked")
			}
		})
	}
}
