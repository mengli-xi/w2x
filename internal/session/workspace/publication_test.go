package workspace

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

func publicationJournal(t *testing.T) Journal {
	t.Helper()
	entry, err := journalSessionForTest(seededStoppedState(t))
	if err != nil {
		t.Fatal(err)
	}
	return Journal{SchemaVersion: JournalSchemaVersion, OperationID: "70000000-0000-4000-8000-000000000021", Kind: KindAttach, CreatedAt: "2026-11-20T10:00:00.000Z", Sessions: []JournalSession{entry}, Bindings: []JournalBinding{}}
}

// TestRegistryStagesBeforeCanonical 通过真实 Registry 入口检查 fresh epoch/journal 的接线与 fence。
func TestRegistryStagesBeforeCanonical(t *testing.T) {
	paths := testPaths(t)
	r, err := NewRegistry(paths)
	if err != nil {
		t.Fatal(err)
	}
	j := publicationJournal(t)
	fence := func(target string) func() error {
		return func() error {
			if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("canonical before rename: %v", err)
			}
			return nil
		}
	}
	if err := r.WriteEpochGuarded(MutatingEpoch(1, j.OperationID), true, fence(paths.AttachmentEpochFile())); err != nil {
		t.Fatal(err)
	}
	if err := r.CreateJournalGuarded(j, fence(paths.AttachmentJournalFile())); err != nil {
		t.Fatal(err)
	}
	if got, _, err := r.ReadJournal(); err != nil || got == nil {
		t.Fatalf("journal = %+v, %v", got, err)
	}
	if err := r.CreateJournal(j); err == nil {
		t.Fatal("existing canonical was accepted")
	} else if failure := protocol.FromError(err); failure.Details["reasonCode"] != "RENAME_TARGET_EXISTS" {
		t.Fatalf("conflict details = %+v", failure.Details)
	}
	if err := r.WriteEpoch(MutatingEpoch(1, j.OperationID), true); err == nil {
		t.Fatal("existing epoch was accepted")
	} else if failure := protocol.FromError(err); failure.Details["reasonCode"] != "RENAME_TARGET_EXISTS" {
		t.Fatalf("epoch conflict details = %+v", failure.Details)
	}
}

// TestFreshEpochRetriesOnlyPublishedDurability 重做 barrier 前精确读回；持续失败仍保留完整 canonical。
func TestFreshEpochRetriesOnlyPublishedDurability(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry-ok", true: "retry-fails"}[fails], func(t *testing.T) {
			paths := testPaths(t)
			r, err := NewRegistry(paths)
			if err != nil {
				t.Fatal(err)
			}
			r.createFile = func(target string, data []byte, fence func() error) error {
				if err := storage.AtomicCreatePrivateFileGuarded(target, data, fence); err != nil {
					return err
				}
				return &storage.DurabilityError{Reason: "DIRECTORY_SYNC_FAILED"}
			}
			barriers := 0
			r.syncDirectory = func(string) error {
				barriers++
				if fails {
					return fs.ErrPermission
				}
				return nil
			}
			epoch := MutatingEpoch(1, "70000000-0000-4000-8000-000000000021")
			err = r.WriteEpochGuarded(epoch, true, nil)
			if (err != nil) != fails || barriers != 1 {
				t.Fatalf("write=%v barriers=%d", err, barriers)
			}
			if fails && !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("lost sync cause: %v", err)
			}
			observed, err := r.ReadEpoch()
			if err != nil || observed == nil || observed.Epoch != 1 {
				t.Fatalf("epoch lost: %+v, %v", observed, err)
			}
		})
	}
}

func TestConfirmJournalChecksExactIntentAndBarrier(t *testing.T) {
	paths := testPaths(t)
	r, err := NewRegistry(paths)
	if err != nil {
		t.Fatal(err)
	}
	j := publicationJournal(t)
	if err := r.WriteEpoch(MutatingEpoch(1, j.OperationID), true); err != nil {
		t.Fatal(err)
	}
	if err := r.CreateJournal(j); err != nil {
		t.Fatal(err)
	}
	barriers := 0
	r.syncDirectory = func(string) error { barriers++; return fs.ErrPermission }
	if err := r.ConfirmJournal(j, nil); err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("sync error = %v", err)
	}
	j.CreatedAt = "2026-11-20T11:00:00.000Z"
	if err := r.ConfirmJournal(j, nil); err == nil {
		t.Fatal("accepted different intent")
	}
	if barriers != 1 {
		t.Fatalf("barriers=%d", barriers)
	}
	if journal, _, err := r.ReadJournal(); err != nil || journal == nil {
		t.Fatal("removed canonical after barrier failure")
	}
}

// TestEpochFenceFailureKeepsCodeAndCanonical 同时覆盖 fresh no-replace 与已有 epoch 原子替换。
func TestEpochFenceFailureKeepsCodeAndCanonical(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		t.Run(map[bool]string{true: "fresh", false: "replace"}[fresh], func(t *testing.T) {
			paths := testPaths(t)
			r, err := NewRegistry(paths)
			if err != nil {
				t.Fatal(err)
			}
			if !fresh {
				if err := r.WriteEpoch(StableEpoch(2), true); err != nil {
					t.Fatal(err)
				}
			}
			failed := RecoveryFailedError("test-epoch-fence")
			err = r.WriteEpochGuarded(MutatingEpoch(3, "70000000-0000-4000-8000-000000000021"), fresh, func() error { return failed })
			if protocol.FromError(err).Code != CodeRecoveryFailed {
				t.Fatalf("fence code changed: %v", err)
			}
			observed, err := r.ReadEpoch()
			if err != nil {
				t.Fatal(err)
			}
			if fresh {
				if observed != nil {
					t.Fatal("fresh epoch crossed failed fence")
				}
			} else if observed == nil || observed.Epoch != 2 {
				t.Fatal("replaced epoch after failed fence")
			}
		})
	}
}
