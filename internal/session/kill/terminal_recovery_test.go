package kill

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/config/store"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/proc"
)

// TestKillContinuesRecordTerminalTransaction 覆盖 record stop/abort 的终态已落盘，但事务尚未清指针的两处中断。
func TestKillContinuesRecordTerminalTransaction(t *testing.T) {
	for _, phase := range []session.RoundPhase{session.RoundPhaseCompleting, session.RoundPhaseAborting} {
		for _, point := range []string{"ledger", "counter"} {
			t.Run(string(phase)+"/"+point, func(t *testing.T) {
				h := newHarness(t)
				running, _ := h.seedRound("record-terminal", phase)
				handle, err := h.locks.Acquire(storage.SessionLockResource(running.ID), lock.OperationRecordMutate, running.CreationOperationID)
				if err != nil {
					t.Fatal(err)
				}
				input := store.RoundTerminalInput{SessionID: running.ID, RecordName: roundRecordName, RoundID: roundID, Status: store.RoundTerminalStopped, Cause: store.RoundTerminationStop, At: running.UpdatedAt, Cleanup: store.RoundCleanupVerified}
				if phase == session.RoundPhaseAborting {
					input.Status = store.RoundTerminalAborted
					input.Cause = store.RoundTerminationUserAbort
				}
				interrupted := errors.New("counter publication interrupted")
				if point == "ledger" {
					h.locks.assert = func() error {
						ledger, err := h.rounds.ReadRound(running.ID, roundRecordName, roundID)
						if err != nil {
							return err
						}
						if ledger.Status.Terminal() {
							return interrupted
						}
						return nil
					}
				}
				_, err = h.rounds.PublishRoundTerminal(handle, input)
				if point == "ledger" && err == nil {
					t.Fatal("expected counter interruption")
				}
				if point == "counter" && err != nil {
					t.Fatal(err)
				}
				if point == "counter" {
					// 计数已发布后，真实 state 仓库在清指针的锁复核边界失败。
					pointerFaultHit := false
					h.locks.assert = func() error { pointerFaultHit = true; return interrupted }
					cleared := *running
					cleared.Revision++
					cleared.ActiveRound = nil
					if err := h.repo.CompareAndSwapState(handle, running.Revision, &cleared); err == nil {
						t.Fatal("expected pointer publication interruption")
					}
					if !pointerFaultHit {
						t.Fatal("pointer write did not reach injected lock boundary")
					}
				}
				h.locks.assert = nil
				_ = h.locks.Release(handle)
				path := filepath.Join(h.paths.SessionsRoot(), running.ID, "records", roundRecordName, "rounds", roundID, "round.json")
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				definition, err := h.rounds.ReadRecordDefinition(running.ID, roundRecordName)
				if err != nil {
					t.Fatal(err)
				}
				expected := 0
				if point == "counter" {
					expected = 1
				}
				if definition.RoundCount != expected {
					t.Fatalf("fault at %s count=%d", point, definition.RoundCount)
				}
				// 只停在 process 批次，以便检查 kill 在删除配置之前补齐计数且没有改写终态。
				h.process.setStopResult(proc.StopResult{Proven: true, Complete: false, MainPID: seedPID})
				_, err = h.kill(running.ID, false)
				pe := h.requireCode(err, CodeKillIncomplete)
				if pe.Details["reasonCode"] != "STOP_INCOMPLETE" || h.process.stopCount() != 1 {
					t.Fatalf("error=%v stop calls=%d", err, h.process.stopCount())
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(before) != string(after) {
					t.Fatal("kill rewrote record terminal facts")
				}
				definition, err = h.rounds.ReadRecordDefinition(running.ID, roundRecordName)
				if err != nil {
					t.Fatal(err)
				}
				ledgers, err := h.rounds.ListRounds(running.ID, roundRecordName)
				if err != nil {
					t.Fatal(err)
				}
				state, ok := h.state(running.ID).(*session.KillingState)
				if !ok || state.Operation.ActiveRound != nil || definition.RoundCount != 1 || len(ledgers) != 1 || definition.LastRoundID == nil || *definition.LastRoundID != roundID {
					t.Fatalf("definition=%+v state=%+v ledgers=%+v", definition, state, ledgers)
				}
				h.process.setStopResult(proc.StopResult{Proven: true, Complete: true, MainPID: seedPID})
				h.useCase = h.newUseCase()
				if _, err := h.kill(running.ID, false); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
