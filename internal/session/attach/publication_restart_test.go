package attach

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/session/workspace"
	"w2x/internal/storage"
)

// TestCoordinatorRestartAtPublicationBoundary 用可控磁盘现场衔接 storage 的子进程崩溃矩阵。
// temp 的存在/正文不构成 intent；只有 kernel no-replace 发布出的 canonical 能驱动 exact replay。
func TestCoordinatorRestartAtPublicationBoundary(t *testing.T) {
	for _, point := range []string{"temp-created", "half-written", "file-synced", "before-rename", "after-rename", "directory-synced"} {
		t.Run(point, func(t *testing.T) {
			h := newHarness(t)
			running := h.seedRunning("alpha")
			cwd := canonicalOf(t, h.currentCwd())
			op, _ := h.newUUID()
			bid, _ := h.newUUID()
			m, err := h.service.buildMutation(mutationInput{target: running, bindingRoot: cwd, bindingID: bid, operationID: op, kind: workspace.KindAttach})
			if err != nil {
				t.Fatal(err)
			}
			document, err := workspace.JournalBytes(m.journal)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.registry.WriteEpoch(workspace.MutatingEpoch(1, op), true); err != nil {
				t.Fatal(err)
			}
			temp := filepath.Join(h.paths.TransactionsRoot(), ".attachment.json.0123456789abcdef0123456789abcdef.tmp")
			file, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			staged := document
			switch point {
			case "temp-created":
				staged = nil
			case "half-written":
				staged = document[:len(document)/2]
			}
			if _, err := file.Write(staged); err != nil {
				t.Fatal(err)
			}
			if point != "temp-created" && point != "half-written" {
				if err := file.Sync(); err != nil {
					t.Fatal(err)
				}
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			published := point == "after-rename" || point == "directory-synced"
			if published {
				if err := storage.RenameNoReplace(temp, h.paths.AttachmentJournalFile()); err != nil {
					t.Fatal(err)
				}
			}
			if point == "directory-synced" {
				if err := storage.SyncDirectory(h.paths.TransactionsRoot()); err != nil {
					t.Fatal(err)
				}
			}
			canonical, err := os.ReadFile(h.paths.AttachmentJournalFile())
			if published {
				if err != nil || !bytes.Equal(canonical, document) {
					t.Fatalf("partial canonical: %v", err)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("unpublished canonical: %v", err)
			}
			deps := h.service.coordinator.deps
			deps.Registry, err = workspace.NewRegistry(h.paths)
			if err != nil {
				t.Fatal(err)
			}
			restarted := &Coordinator{deps: deps}
			if _, err := restarted.Reconcile("70000000-0000-4000-8000-000000000099"); err != nil {
				t.Fatal(err)
			}
			expected, _ := workspace.DigestOfState(running)
			if published {
				expected = m.journal.Sessions[0].Final.StateDigest
			}
			actual, err := workspace.DigestOfState(h.state(running.ID))
			if err != nil || actual != expected {
				t.Fatalf("state = %s, want %s (%v)", actual, expected, err)
			}
			if (h.binding(cwd) != nil) != published {
				t.Fatal("temp affected binding or replay failed")
			}
			if !published {
				if _, err := os.Lstat(temp); err != nil {
					t.Fatal("reconcile cleaned unpublished temp")
				}
			}
			h.requireEvenEpoch()
		})
	}
}
