package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// writeRawState 在临时 HOME 里写入一份原始 state 文件，用于构造损坏用例。
func writeRawState(t *testing.T, paths storage.Paths, sessionID string, document []byte) string {
	t.Helper()
	directory := filepath.Join(paths.SessionsRoot(), sessionID)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	target := filepath.Join(directory, "session.json")
	if err := os.WriteFile(target, document, 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatalf("chmod state: %v", err)
	}
	return target
}

// TestRepositoryCreateAndReadState 覆盖 initial state 的发布与读回。
func TestRepositoryCreateAndReadState(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	state, err := repository.ReadState(fixtureSessionID)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if state == nil {
		t.Fatal("ReadState returned no state")
	}
	if state.Lifecycle() != StatusCreating || state.Identity().Revision != 1 {
		t.Fatalf("state = %s rev %d", state.Lifecycle(), state.Identity().Revision)
	}
	if state.Identity().Attachments == nil || len(state.Identity().Attachments) != 0 {
		t.Fatalf("attachments = %v, want empty non-nil", state.Identity().Attachments)
	}

	path, err := repository.StatePath(fixtureSessionID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat state: %v", err)
	}
	if info.Mode().Perm() != storage.PrivateFileMode {
		t.Fatalf("state mode = %v, want 0600", info.Mode().Perm())
	}
}

// TestRepositoryCreateStateRequiresReservation 要求 name reservation 先存在且指向同一 Session。
func TestRepositoryCreateStateRequiresReservation(t *testing.T) {
	paths := fixturePaths(t)
	repository := fixtureRepository(t, paths, nil)

	err := repository.CreateState(fixtureNameLockHandle(), fixtureCreatingState(nil))
	requireProtocolError(t, err, CodeNameIndexCorrupt)

	other := NewNameRecord(fixtureSessionName, fixtureOtherSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})
	if err := repository.CreateNameRecord(fixtureNameLockHandle(), other); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	err = repository.CreateState(fixtureNameLockHandle(), fixtureCreatingState(nil))
	requireProtocolError(t, err, CodeNameIndexCorrupt)
}

// TestRepositoryCreateStateTwiceConflicts create-if-absent 不允许覆盖已有 state。
func TestRepositoryCreateStateTwiceConflicts(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)
	err := repository.CreateState(fixtureNameLockHandle(), fixtureCreatingState(nil))
	requireProtocolError(t, err, CodeStateConflict)
}

// TestRepositoryWritesRequireMatchingLock 拒绝错误资源或缺失的锁。
func TestRepositoryWritesRequireMatchingLock(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
	asNext(fixtureCreatingState(nil), next)

	err := repository.CompareAndSwapState(nil, 1, next)
	requireProtocolError(t, err, CodeLockNotHeld)

	err = repository.CompareAndSwapState(fixtureNameLockHandle(), 1, next)
	requireProtocolError(t, err, CodeLockNotHeld)

	// name 记录写入同样要求 name 资源锁，session 锁不能替代。
	err = repository.CreateNameRecord(fixtureSessionLockHandle(), NewNameRecord("other-name", fixtureOtherSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime}))
	requireProtocolError(t, err, CodeLockNotHeld)
}

// TestRepositoryCompareAndSwapWritesNextRevision 覆盖合法 CAS。
func TestRepositoryCompareAndSwapWritesNextRevision(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	previous, err := repository.ReadState(fixtureSessionID)
	if err != nil || previous == nil {
		t.Fatalf("ReadState: %v", err)
	}
	next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
	asNext(previous, next)
	if err := repository.CompareAndSwapState(fixtureSessionLockHandle(), 1, next); err != nil {
		t.Fatalf("CompareAndSwapState: %v", err)
	}
	stored, err := repository.ReadState(fixtureSessionID)
	if err != nil || stored == nil {
		t.Fatalf("ReadState: %v", err)
	}
	if stored.Identity().Revision != 2 {
		t.Fatalf("revision = %d, want 2", stored.Identity().Revision)
	}
	creating, ok := stored.(*CreatingState)
	if !ok || creating.Candidate == nil || creating.Candidate.Stage != CandidateStagePlanned {
		t.Fatalf("stored state lost the candidate: %#v", stored)
	}
}

// TestRepositoryCompareAndSwapRejectsRevisionMismatch 拒绝过期 revision 且不覆盖内容。
func TestRepositoryCompareAndSwapRejectsRevisionMismatch(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)
	path, err := repository.StatePath(fixtureSessionID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}

	next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
	asNext(fixtureCreatingState(nil), next)
	err = repository.CompareAndSwapState(fixtureSessionLockHandle(), 7, next)
	staleConflict := requireProtocolError(t, err, CodeStateConflict)
	if staleConflict.Details["reasonCode"] != "STATE_REVISION_MISMATCH" {
		t.Fatalf("reasonCode = %v", staleConflict.Details["reasonCode"])
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if string(before) != string(after) {
		t.Fatal("state file was overwritten despite CAS conflict")
	}
}

// TestRepositoryCompareAndSwapPropagatesLockLoss 校验锁丢失时写入被拒绝且不落盘。
//
// 锁端口返回的 SESSION_LOCK_LOST 必须原样上抛：调用方据此停止后续 effect，而不是当成可重试的 IO 错误。
func TestRepositoryCompareAndSwapPropagatesLockLoss(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	lost := protocol.NewError(protocol.CategoryOperational, CodeLockNotHeld, "Session mutation lock ownership was lost", nil)
	repository := fixtureRepository(t, paths, &fakeLockAsserter{err: lost})
	path, err := repository.StatePath(fixtureSessionID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
	asNext(fixtureCreatingState(nil), next)
	requireProtocolError(t, repository.CompareAndSwapState(fixtureSessionLockHandle(), 1, next), CodeLockNotHeld)
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if string(before) != string(after) {
		t.Fatal("state file was overwritten without a proven lock")
	}
}

// TestRepositoryCompareAndSwapRejectsLockLost 用真实锁验证锁丢失后拒绝写入。
func TestRepositoryCompareAndSwapRejectsLockLost(t *testing.T) {
	requireProcessIdentity(t)
	paths := fixturePaths(t)
	seedSession(t, paths)
	locker, err := lock.New(lock.Options{Paths: paths})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	repository, err := NewRepository(RepositoryOptions{Paths: paths, Locks: locker})
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	handle, err := locker.Acquire(storage.SessionLockResource(fixtureSessionID), lock.OperationSessionStart, fixtureOperationID)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	previous, err := repository.ReadState(fixtureSessionID)
	if err != nil || previous == nil {
		t.Fatalf("ReadState: %v", err)
	}
	next := fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned)))
	asNext(previous, next)
	if err := repository.CompareAndSwapState(handle, 1, next); err != nil {
		t.Fatalf("CompareAndSwapState: %v", err)
	}

	if result := locker.Release(handle); !result.Released {
		t.Fatalf("Release failed: %+v", result)
	}
	second := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnStarted)))
	asNext(next, second)
	err = repository.CompareAndSwapState(handle, 2, second)
	requireProtocolError(t, err, CodeLockNotHeld)
}

// TestRepositoryReadStateMissing 对不存在的 Session 返回 (nil, nil)。
func TestRepositoryReadStateMissing(t *testing.T) {
	paths := fixturePaths(t)
	repository := fixtureRepository(t, paths, nil)
	state, err := repository.ReadState(fixtureSessionID)
	if err != nil || state != nil {
		t.Fatalf("ReadState = (%v, %v), want (nil, nil)", state, err)
	}
	invalidID := requireProtocolError(t, readStateError(repository, "NOT-A-UUID"), lock.CodeStateIOFailed)
	if invalidID.Details["reasonCode"] != "SESSION_ID_INVALID" {
		t.Fatalf("reasonCode = %v", invalidID.Details["reasonCode"])
	}
}

// readStateError 把 ReadState 的错误转成 error，便于断言。
func readStateError(repository *Repository, sessionID string) error {
	_, err := repository.ReadState(sessionID)
	return err
}

// TestRepositoryReadStateRejectsUnsafeEntries 拒绝符号链接、非普通文件与宽权限。
func TestRepositoryReadStateRejectsUnsafeEntries(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		target := filepath.Join(paths.SessionsRoot(), fixtureSessionID)
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		realFile := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(realFile, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("write real file: %v", err)
		}
		if err := os.Symlink(realFile, filepath.Join(target, "session.json")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := readStateError(repository, fixtureSessionID)
		failure := requireProtocolError(t, err, lock.CodeStateIOFailed)
		if failure.Details["reasonCode"] != "FILE_NOT_REGULAR" {
			t.Fatalf("reasonCode = %v", failure.Details["reasonCode"])
		}
	})

	t.Run("non-regular", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		target := filepath.Join(paths.SessionsRoot(), fixtureOtherSessionID, "session.json")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		err := readStateError(repository, fixtureOtherSessionID)
		failure := requireProtocolError(t, err, lock.CodeStateIOFailed)
		if failure.Details["reasonCode"] != "FILE_NOT_REGULAR" {
			t.Fatalf("reasonCode = %v", failure.Details["reasonCode"])
		}
	})

	t.Run("wide-mode", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		seedSession(t, paths)
		path := filepath.Join(paths.SessionsRoot(), fixtureSessionID, "session.json")
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		err := readStateError(repository, fixtureSessionID)
		failure := requireProtocolError(t, err, lock.CodeStateIOFailed)
		if failure.Details["reasonCode"] != "FILE_MODE_INVALID" {
			t.Fatalf("reasonCode = %v", failure.Details["reasonCode"])
		}
	})
}

// TestRepositoryReadStateRejectsOversizeAndMismatch 拒绝超限文件与 id 不一致。
func TestRepositoryReadStateRejectsOversizeAndMismatch(t *testing.T) {
	t.Run("oversize", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		document := make([]byte, MaxStateBytes+16)
		for index := range document {
			document[index] = ' '
		}
		writeRawState(t, paths, fixtureSessionID, document)
		err := readStateError(repository, fixtureSessionID)
		failure := requireProtocolError(t, err, CodeStateSchemaInvalid)
		if failure.Details["reason"] != "state-over-limit" {
			t.Fatalf("reason = %v", failure.Details["reason"])
		}
	})

	t.Run("id-mismatch", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		other := fixtureCreatingState(nil)
		other.ID = fixtureOtherSessionID
		document, err := EncodeState(other)
		if err != nil {
			t.Fatalf("EncodeState: %v", err)
		}
		writeRawState(t, paths, fixtureSessionID, document)
		failure := requireProtocolError(t, readStateError(repository, fixtureSessionID), CodeStateSchemaInvalid)
		if failure.Details["reason"] != "session-id-mismatch" {
			t.Fatalf("reason = %v", failure.Details["reason"])
		}
	})

	t.Run("duplicate-key", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		document, err := EncodeState(fixtureCreatingState(nil))
		if err != nil {
			t.Fatalf("EncodeState: %v", err)
		}
		broken := strings.Replace(string(document), `"status":"creating"`, `"status":"creating","status":"creating"`, 1)
		writeRawState(t, paths, fixtureSessionID, []byte(broken))
		failure := requireProtocolError(t, readStateError(repository, fixtureSessionID), CodeStateSchemaInvalid)
		if failure.Details["reason"] != "duplicate-key" {
			t.Fatalf("reason = %v", failure.Details["reason"])
		}
	})
}

// TestRepositoryListStatesIsolatesEntryFailures 单条目损坏不影响其它条目。
func TestRepositoryListStatesIsolatesEntryFailures(t *testing.T) {
	paths := fixturePaths(t)
	seedSession(t, paths)
	repository := fixtureRepository(t, paths, nil)

	// 损坏的 state 文件。
	writeRawState(t, paths, fixtureOtherSessionID, []byte("{\"schemaVersion\":1}\n"))
	// 非 UUID 目录。
	if err := os.MkdirAll(filepath.Join(paths.SessionsRoot(), "not-a-session"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// 缺少 state 文件的 UUID 目录。
	missingID := fixtureUUID(9)
	if err := os.MkdirAll(filepath.Join(paths.SessionsRoot(), missingID), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// 指向目录的符号链接。
	symlinkID := fixtureUUID(10)
	if err := os.Symlink(paths.SessionsRoot(), filepath.Join(paths.SessionsRoot(), symlinkID)); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	items, err := repository.ListStates()
	if err != nil {
		t.Fatalf("ListStates: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("items = %d, want 5: %#v", len(items), items)
	}
	byID := map[string]StateListItem{}
	for _, item := range items {
		byID[item.SessionID] = item
	}
	valid, ok := byID[fixtureSessionID]
	if !ok || valid.State == nil || valid.Err != nil {
		t.Fatalf("valid entry = %#v", valid)
	}
	for _, key := range []string{fixtureOtherSessionID, "not-a-session", missingID, symlinkID} {
		item, ok := byID[key]
		if !ok {
			t.Fatalf("missing entry %q in %#v", key, items)
		}
		if item.Err == nil || item.State != nil {
			t.Fatalf("entry %q = %#v, want error", key, item)
		}
	}
	if byID[missingID].Err.Details["reasonCode"] != "SESSION_ENUMERATION_STATE_MISSING" {
		t.Fatalf("missing state reason = %v", byID[missingID].Err.Details["reasonCode"])
	}
	if byID[symlinkID].Err.Details["reasonCode"] != "SESSION_ENUMERATION_ENTRY_INVALID" {
		t.Fatalf("symlink reason = %v", byID[symlinkID].Err.Details["reasonCode"])
	}
}

// TestRepositoryListStatesEmpty 空 namespace 返回空切片而不是错误。
func TestRepositoryListStatesEmpty(t *testing.T) {
	paths := fixturePaths(t)
	repository := fixtureRepository(t, paths, nil)
	items, err := repository.ListStates()
	if err != nil {
		t.Fatalf("ListStates: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("items = %#v", items)
	}
}

// TestAbandonEmptyDirectory 只删除本次独占创建且仍为空的目录。
func TestAbandonEmptyDirectory(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	abandonEmptyDirectory(empty)
	if _, err := os.Lstat(empty); !os.IsNotExist(err) {
		t.Fatalf("empty directory still exists: %v", err)
	}

	nonEmpty := filepath.Join(t.TempDir(), "non-empty")
	if err := os.Mkdir(nonEmpty, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "session.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	abandonEmptyDirectory(nonEmpty)
	if _, err := os.Lstat(nonEmpty); err != nil {
		t.Fatalf("non-empty directory was removed: %v", err)
	}
}

// TestSystemClock 提供单调可用的当前时间。
func TestSystemClock(t *testing.T) {
	clock := SystemClock{}
	if FormatTimestamp(clock.Now()) == "" {
		t.Fatal("SystemClock.Now produced an empty timestamp")
	}
	if !ValidTimestamp(FormatTimestamp(clock.Now())) {
		t.Fatal("SystemClock.Now is not formatted canonically")
	}
}

// TestUnsupportedSelectorKind 覆盖 selector 种类穷尽分支。
func TestUnsupportedSelectorKind(t *testing.T) {
	requireProtocolError(t, unsupportedSelectorKindError("x"), CodeSelectorInvalid)
}

// TestRepositoryRequiresDependencies 缺少依赖时构造失败。
func TestRepositoryRequiresDependencies(t *testing.T) {
	paths := fixturePaths(t)
	if _, err := NewRepository(RepositoryOptions{Paths: paths}); err == nil {
		t.Fatal("NewRepository accepted a missing lock asserter")
	}
	if _, err := NewRepository(RepositoryOptions{Locks: &fakeLockAsserter{}}); err == nil {
		t.Fatal("NewRepository accepted missing paths")
	}
}

// TestRepositoryCreateNameRecordConflicts 同名记录不允许被覆盖。
func TestRepositoryCreateNameRecordConflicts(t *testing.T) {
	paths := fixturePaths(t)
	repository := fixtureRepository(t, paths, nil)
	record := NewNameRecord(fixtureSessionName, fixtureSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})
	if err := repository.CreateNameRecord(fixtureNameLockHandle(), record); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	err := repository.CreateNameRecord(fixtureNameLockHandle(), record)
	failure := requireProtocolError(t, err, CodeStateConflict)
	if failure.Details["reasonCode"] != "NAME_RECORD_EXISTS" {
		t.Fatalf("reasonCode = %v", failure.Details["reasonCode"])
	}
	// 记录的初始 phase 必须是 reserved，且 createdAt/updatedAt 相同。
	other := NewNameRecord("other-name", fixtureOtherSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})
	other.Phase = NamePhaseActive
	requireProtocolError(t, repository.CreateNameRecord(
		&lock.Handle{Resource: storage.SessionNameLockResource("other-name")}, other), CodeStateSchemaInvalid)
}
