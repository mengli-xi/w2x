package kill

import (
	"testing"

	"w2x/internal/process"
	"w2x/internal/session/killstore"
)

// transientIdentity 在每次真实采集前注入一次 timeout，确认只重读证明、不重放 Stop。
type transientIdentity struct {
	process.Identity
	calls int
}

func (f *transientIdentity) Observe(pid int) process.Observation {
	f.calls++
	if f.calls%2 == 1 {
		return process.Unknown(process.ReasonTimeout)
	}
	return f.Identity.Observe(pid)
}

func TestKillRetriesIdentityWithoutRepeatingStop(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("retry-birth")
	identity := &transientIdentity{Identity: h.identity}
	h.deps.Identity = identity
	h.useCase = h.newUseCase()
	result, err := h.kill(running.ID, false)
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if identity.calls != 2 || h.process.stopCount() != 1 || result.Receipt.Resources.Process != killstore.StatusDeleted {
		t.Fatalf("reads=%d stop=%d receipt=%+v", identity.calls, h.process.stopCount(), result.Receipt)
	}
}
