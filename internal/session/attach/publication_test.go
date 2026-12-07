package attach

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/session/workspace"
	"w2x/internal/storage"
)

// uncertainRegistry 模拟 rename 已生效，但目录 barrier 持续失败；正文仍能精确读回。
type uncertainRegistry struct {
	*workspace.Registry
	fail     bool
	confirms int
}

func (r *uncertainRegistry) CreateJournalGuarded(j workspace.Journal, fence func() error) error {
	if err := r.Registry.CreateJournalGuarded(j, fence); err != nil {
		return err
	}
	return errors.New("publication durability unconfirmed")
}
func (r *uncertainRegistry) ConfirmJournal(j workspace.Journal, fence func() error) error {
	r.confirms++
	if r.fail {
		return errors.New("directory barrier still unavailable")
	}
	return r.Registry.ConfirmJournal(j, fence)
}

// TestPublicationBarrierStopsFinalWrites 走真实 attach 入口，不能用“读回相同”跳过失败的目录同步。
func TestPublicationBarrierStopsFinalWrites(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	cwd := canonicalOf(t, h.currentCwd())
	uncertain := &uncertainRegistry{Registry: h.registry, fail: true}
	h.service.coordinator.deps.Registry = uncertain
	h.useCase.service.coordinator = h.service.coordinator
	_, err := h.attach("alpha")
	if err == nil || uncertain.confirms != 1 {
		t.Fatalf("attach = %v, barriers = %d", err, uncertain.confirms)
	}
	if got := h.state(running.ID); got.Identity().Revision != running.Revision || len(got.Identity().Attachments) != 0 {
		t.Fatal("final state crossed failed barrier")
	}
	if h.binding(cwd) != nil {
		t.Fatal("binding crossed failed barrier")
	}
	if journal, _, err := h.registry.ReadJournal(); err != nil || journal == nil {
		t.Fatalf("published intent lost: %v", err)
	}
	// 重建 coordinator；恢复也必须先过 barrier，而不是仅 initial publisher 需要它。
	h.service.coordinator = &Coordinator{deps: h.service.coordinator.deps}
	h.useCase.service.coordinator = h.service.coordinator
	if _, err := h.service.Reconcile("70000000-0000-4000-8000-000000000099"); err == nil {
		t.Fatal("recovery crossed failed barrier")
	}
	if len(h.state(running.ID).Identity().Attachments) != 0 {
		t.Fatal("recovery wrote final before barrier")
	}
	uncertain.fail = false
	if _, err := h.attach("alpha"); err != nil {
		t.Fatal(err)
	}
	if h.binding(cwd) == nil {
		t.Fatal("recovery did not publish binding")
	}
	h.requireEvenEpoch()
}

// TestReconcileAtEachFinalBoundary 重建 coordinator 覆盖两个 session final、binding、journal unlink 后的现场。
func TestReconcileAtEachFinalBoundary(t *testing.T) {
	for _, step := range []int{0, 1, 2, 3, 4, 5} {
		t.Run(string(rune('0'+step)), func(t *testing.T) {
			h := newHarness(t)
			h.seedRunning("alpha")
			beta := h.seedRunning("beta")
			if _, err := h.attach("alpha"); err != nil {
				t.Fatal(err)
			}
			cwd := canonicalOf(t, h.currentCwd())
			op, _ := h.newUUID()
			bid, _ := h.newUUID()
			m, err := h.service.buildMutation(mutationInput{target: beta, bindingRoot: cwd, currentBinding: h.binding(cwd), bindingID: bid, operationID: op, kind: workspace.KindAttach})
			if err != nil {
				t.Fatal(err)
			}
			h.publishJournal(m, op)
			states, err := m.journal.DecodedStates()
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < step && i < len(states); i++ {
				entry := m.journal.Sessions[i]
				if err := h.repo.CompareAndSwapState(h.mustLock(entry.SessionID), entry.Expected.Revision, states[i]); err != nil {
					t.Fatal(err)
				}
				h.releaseLock(entry.SessionID)
			}
			if step >= 3 {
				if err := h.bindings.Write(*m.journal.Bindings[0].FinalBinding); err != nil {
					t.Fatal(err)
				}
			}
			if step == 4 {
				if err := os.Remove(h.paths.AttachmentJournalFile()); err != nil {
					t.Fatal(err)
				}
			}
			if step == 5 {
				if err := h.registry.RemoveJournal(); err != nil {
					t.Fatal(err)
				}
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
			for i, entry := range m.journal.Sessions {
				digest, err := workspace.DigestOfState(h.state(entry.SessionID))
				if err != nil || digest != entry.Final.StateDigest {
					t.Fatalf("final %d: %s, %v", i, digest, err)
				}
			}
			if binding := h.binding(cwd); binding == nil || binding.SessionID != beta.ID {
				t.Fatalf("binding = %+v", binding)
			}
			h.requireEvenEpoch()
		})
	}
}

// TestUnpublishedTempsDoNotBlockOtherSession 不提升临时正文、不清理未知条目，也不堵住别的 Session。
func TestUnpublishedTempsDoNotBlockOtherSession(t *testing.T) {
	h := newHarness(t)
	h.seedRunning("alpha")
	h.seedRunning("beta")
	if err := h.registry.WriteEpoch(workspace.MutatingEpoch(1, "70000000-0000-4000-8000-000000000098"), true); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".attachment.json.0123456789abcdef0123456789abcdef.tmp", "unknown"} {
		if err := os.WriteFile(filepath.Join(h.paths.TransactionsRoot(), name), []byte("{half"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(h.paths.TransactionsRoot(), "unknown-link")
	if err := os.Symlink("missing", link); err != nil {
		t.Fatal(err)
	}
	// 只读观察不修 epoch、不清临时文件。
	if _, err := h.registry.Observe(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.attach("beta"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".attachment.json.0123456789abcdef0123456789abcdef.tmp", "unknown", "unknown-link"} {
		if _, err := os.Lstat(filepath.Join(h.paths.TransactionsRoot(), name)); err != nil {
			t.Fatal(err)
		}
	}
	h.requireEvenEpoch()
}

func TestOldEmptyOrPartialJournalFailsClosed(t *testing.T) {
	for _, body := range []string{"", "{\"schemaVersion\":1,"} {
		t.Run(body, func(t *testing.T) {
			h := newHarness(t)
			running := h.seedRunning("alpha")
			if err := h.registry.WriteEpoch(workspace.MutatingEpoch(1, "70000000-0000-4000-8000-000000000098"), true); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(h.paths.AttachmentJournalFile(), []byte(body), storage.PrivateFileMode); err != nil {
				t.Fatal(err)
			}
			_, err := h.attach("alpha")
			h.requireCode(err, CodeRecoveryFailed)
			if h.state(running.ID).Identity().Revision != running.Revision {
				t.Fatal("corrupt canonical changed state")
			}
			if data, err := os.ReadFile(h.paths.AttachmentJournalFile()); err != nil || string(data) != body {
				t.Fatal("corrupt canonical was removed or rewritten")
			}
		})
	}
}
