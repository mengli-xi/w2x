package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/protocol"
)

// TestDeleteCreatingStateRemovesStateAndDirectory 验证回滚删除只清掉本次创建留下的 state。
func TestDeleteCreatingStateRemovesStateAndDirectory(t *testing.T) {
	paths := fixturePaths(t)
	state := seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	if err := repository.DeleteCreatingState(fixtureSessionLockHandle(), state.Identity().Revision, fixtureSessionID); err != nil {
		t.Fatalf("DeleteCreatingState: %v", err)
	}
	if remaining, err := repository.ReadState(fixtureSessionID); err != nil || remaining != nil {
		t.Fatalf("state after delete = %v, err = %v", remaining, err)
	}
	directory := filepath.Join(paths.SessionsRoot(), fixtureSessionID)
	if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session directory must be removed: %v", err)
	}
}

// TestDeleteCreatingStateRejectsStaleRevisionOrLifecycle 验证删除前必须证明 revision 与 lifecycle。
func TestDeleteCreatingStateRejectsStaleRevisionOrLifecycle(t *testing.T) {
	paths := fixturePaths(t)
	state := seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	requireProtocolError(t, repository.DeleteCreatingState(fixtureSessionLockHandle(), state.Identity().Revision+1, fixtureSessionID), CodeStateConflict)

	// running state 不能被创建回滚删除；先把它换成 running（需要 name 记录交叉校验通过）。
	// creating → running 现在要求 preflight 证据（session-state.md §4），因此先把 creating 推进到
	// candidate-preflight，再激活 name 并发布 running——与 create 的真实顺序一致。
	candidate := fixtureCandidate(CandidateStagePreflight)
	preflightCreating := fixtureCreatingState(&candidate)
	preflightCreating.Revision = state.Identity().Revision + 1
	preflightCreating.UpdatedAt = fixtureLater
	if err := repository.CompareAndSwapState(fixtureSessionLockHandle(), state.Identity().Revision, preflightCreating); err != nil {
		t.Fatalf("CompareAndSwapState(preflight): %v", err)
	}
	active := NewNameRecord(fixtureSessionName, fixtureSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime}).
		Activated(fixtureFixedClock{now: fixtureTime})
	if err := repository.UpdateNameRecord(fixtureNameLockHandle(), active); err != nil {
		t.Fatalf("activate name: %v", err)
	}
	running := fixtureRunningStateFor(fixtureIncarnationID, fixtureOperationID)
	running.Revision = preflightCreating.Revision + 1
	running.UpdatedAt = fixtureLater
	if err := repository.CompareAndSwapState(fixtureSessionLockHandle(), preflightCreating.Revision, running); err != nil {
		t.Fatalf("CompareAndSwapState: %v", err)
	}
	requireProtocolError(t, repository.DeleteCreatingState(fixtureSessionLockHandle(), running.Revision, fixtureSessionID), CodeStateTransitionInvalid)
}

// TestDeleteNameRecordOnlyReservedMatchingSession 验证 name 记录删除的封闭条件。
func TestDeleteNameRecordOnlyReservedMatchingSession(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	otherID := "70000000-0000-4000-8000-000000000001"
	requireProtocolError(t, repository.DeleteNameRecord(fixtureNameLockHandle(), fixtureSessionName, otherID), CodeStateConflict)

	record, err := repository.ReadNameRecord(fixtureSessionName)
	if err != nil || record == nil {
		t.Fatalf("name record = %v, err = %v", record, err)
	}
	if record.Phase != NamePhaseReserved {
		t.Fatalf("phase = %s", record.Phase)
	}
	if err := repository.DeleteNameRecord(fixtureNameLockHandle(), fixtureSessionName, fixtureSessionID); err != nil {
		t.Fatalf("DeleteNameRecord: %v", err)
	}
	remaining, err := repository.ReadNameRecord(fixtureSessionName)
	if err != nil || remaining != nil {
		t.Fatalf("name record after delete = %v, err = %v", remaining, err)
	}

	// active 记录属于 kill 的收尾语义，删除必须被拒绝。
	if err := repository.CreateNameRecord(fixtureNameLockHandle(), NewNameRecord(fixtureSessionName, fixtureSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})); err != nil {
		t.Fatalf("recreate name record: %v", err)
	}
	active := NewNameRecord(fixtureSessionName, fixtureSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime}).
		Activated(fixtureFixedClock{now: fixtureTime})
	if err := repository.UpdateNameRecord(fixtureNameLockHandle(), active); err != nil {
		t.Fatalf("activate name record: %v", err)
	}
	requireProtocolError(t, repository.DeleteNameRecord(fixtureNameLockHandle(), fixtureSessionName, fixtureSessionID), CodeStateTransitionInvalid)
}

// TestDeleteCreatingStateRequiresLock 验证没有锁复核就拒绝删除。
func TestDeleteCreatingStateRequiresLock(t *testing.T) {
	paths := fixturePaths(t)
	state := seedSession(t, paths)
	lost := protocol.NewError(protocol.CategoryOperational, CodeLockNotHeld, "Session mutation lock ownership was lost", nil)
	repository := fixtureRepository(t, paths, &fakeLockAsserter{err: lost})
	requireProtocolError(t, repository.DeleteCreatingState(fixtureSessionLockHandle(), state.Identity().Revision, fixtureSessionID), CodeLockNotHeld)
	if remaining, err := repository.ReadState(fixtureSessionID); err != nil || remaining == nil {
		t.Fatalf("state must be untouched: %v, err = %v", remaining, err)
	}
}
