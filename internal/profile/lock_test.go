package profile

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// TestProfileLockBusyPreservesRetryableCode 覆盖真实闸门的立即 busy，不用等真实 10 s。
func TestProfileLockBusyPreservesRetryableCode(t *testing.T) {
	s, ref := fixture(t)
	before := mustCreate(t, s, ref)
	path, err := s.Dirs.Path(ref, false)
	if err != nil {
		t.Fatal(err)
	}
	ownerLocker := s.Locks
	owner, err := ownerLocker.Acquire(storage.ProfileLockResource(path), lock.OperationProfileMutate, "10000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	defer ownerLocker.Release(owner)
	paths, err := storage.NewPaths(s.Dirs.Home)
	if err != nil {
		t.Fatal(err)
	}
	contender, err := lock.New(lock.Options{Paths: paths, Identity: testIdentity{}, WaitBudget: -1})
	if err != nil {
		t.Fatal(err)
	}
	s.Locks = contender
	_, _, err = s.EditRules(ref, RuleEditInput{Operation: "add", Name: "busy", Value: "x"})
	code(t, err, lock.CodeLocked)
	pe := protocol.FromError(err)
	if pe.Category != protocol.CategoryOperational || strings.Contains(strings.ToLower(pe.Message), "session") || !strings.Contains(pe.Message, "Profile") {
		t.Fatalf("error=%+v", pe)
	}
	if pe.Details["reasonCode"] != "QUEUE_GATE_BUSY" || pe.Details["resourceKind"] != "profile" || pe.Details["path"] != path {
		t.Fatalf("details=%v", pe.Details)
	}
	if _, ok := pe.Details["waitedMs"]; !ok {
		t.Fatalf("waitedMs missing: %v", pe.Details)
	}
	after, err := s.Read(ref)
	if err != nil || after.Digest != before.Digest {
		t.Fatalf("busy mutation changed content: %+v %v", after, err)
	}
}

// serialProfileLocks 只模拟锁端口契约：Acquire 到 Release 的整个区间互斥，无定时器或等待预算。
// AssertOwned 使测试仍能发现 Store 漏取锁/使用错 handle 的实现错误。
type serialProfileLocks struct {
	mu       sync.Mutex
	current  *lock.Handle
	acquired int
	released int
}

func (l *serialProfileLocks) Acquire(resource storage.LockResource, operation lock.Operation, id string) (*lock.Handle, error) {
	if resource.Kind != storage.LockResourceProfile {
		return nil, errors.New("profile test: unexpected resource")
	}
	l.mu.Lock()
	l.current = &lock.Handle{Resource: resource, Operation: operation, OperationID: id, OwnerToken: id}
	l.acquired++
	return l.current, nil
}
func (l *serialProfileLocks) AssertOwned(handle *lock.Handle) error {
	if handle == nil || l.current != handle {
		return errors.New("profile test: lock not owned")
	}
	return nil
}
func (l *serialProfileLocks) Release(handle *lock.Handle) lock.ReleaseResult {
	if err := l.AssertOwned(handle); err != nil {
		panic(err)
	}
	l.current = nil
	l.released++
	l.mu.Unlock()
	return lock.ReleaseResult{Released: true}
}

// failingProfileLocks 不允许在获取失败后继续做任何 mutation/fence/release。
type failingProfileLocks struct{ err error }

func (l failingProfileLocks) Acquire(storage.LockResource, lock.Operation, string) (*lock.Handle, error) {
	return nil, l.err
}
func (failingProfileLocks) AssertOwned(*lock.Handle) error          { panic("unexpected AssertOwned") }
func (failingProfileLocks) Release(*lock.Handle) lock.ReleaseResult { panic("unexpected Release") }

func TestProfileLockFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		code string
		want string
	}{
		{lock.CodeLocked, lock.CodeLocked},
		{lock.CodeStateIOFailed, protocol.CodeProfileIO},
		{protocol.CodeCancelled, protocol.CodeCancelled},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s, ref := fixture(t)
			before := mustCreate(t, s, ref)
			s.Locks = failingProfileLocks{protocol.NewError(protocol.CategoryOperational, tc.code, "Session resource failure", protocol.Object{"reasonCode": "QUEUE_GATE_BUSY", "waitedMs": int64(10001), "resourceKind": "profile", "operation": "profile.mutate"})}
			_, _, err := s.EditRules(ref, RuleEditInput{Operation: "add", Name: "busy", Value: "x"})
			code(t, err, tc.want)
			pe := protocol.FromError(err)
			if tc.code == lock.CodeLocked && (pe.Details["waitedMs"] != int64(10001) || pe.Details["reasonCode"] != "QUEUE_GATE_BUSY" || pe.Unwrap() != nil || strings.Contains(pe.Message, "Session")) {
				t.Fatalf("busy error=%+v", pe)
			}
			after, err := s.Read(ref)
			if err != nil || after.Digest != before.Digest {
				t.Fatalf("mutation after failed lock: %v %v", after, err)
			}
		})
	}
}
