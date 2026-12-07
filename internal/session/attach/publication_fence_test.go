package attach

import (
	"testing"

	"w2x/internal/session/workspace"
)

// changedEpochRegistry 模拟文件边界在 journal temp 写入期间失去原 odd 前提。
type changedEpochRegistry struct{ *workspace.Registry }

func (r changedEpochRegistry) CreateJournalGuarded(j workspace.Journal, fence func() error) error {
	if err := r.WriteEpoch(workspace.StableEpoch(4), false); err != nil {
		return err
	}
	return r.Registry.CreateJournalGuarded(j, fence)
}

func TestJournalFenceRechecksEpochBeforePublication(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	h.useCase.service.coordinator.deps.Registry = changedEpochRegistry{h.registry}
	_, err := h.attach("alpha")
	h.requireCode(err, CodeRecoveryFailed)
	if journal, _, err := h.registry.ReadJournal(); err != nil || journal != nil {
		t.Fatalf("published after epoch changed: %+v, %v", journal, err)
	}
	if state := h.state(running.ID); state.Identity().Revision != running.Revision {
		t.Fatal("state crossed failed epoch fence")
	}
}
