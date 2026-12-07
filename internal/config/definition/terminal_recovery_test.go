package definition

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/config/store"
	"w2x/internal/session"
)

// TestRecordTerminalRetryRepairsCounters 在两处发布边界中断真实 stop/abort，再从同一入口恢复。
func TestRecordTerminalRetryRepairsCounters(t *testing.T) {
	for _, abort := range []bool{false, true} {
		for _, point := range []string{"ledger", "counter"} {
			name := "stop/" + point
			if abort {
				name = "abort/" + point
			}
			t.Run(name, func(t *testing.T) {
				h := newHarness(t, runningState())
				h.mustCreateRecord("login")
				started := h.startRound(t, "login")
				injected := errors.New("terminal publication interrupted")
				if point == "ledger" {
					h.locker.assert = func() error {
						ledger, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
						if err != nil {
							return err
						}
						if ledger.Status.Terminal() {
							return injected
						}
						return nil
					}
				} else {
					h.states.beforeCAS = func(next session.State) error {
						if next.(*session.RunningState).ActiveRound == nil {
							return injected
						}
						return nil
					}
				}
				invoke := func() error {
					if abort {
						_, _, _, err := h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"})
						return err
					}
					_, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"})
					return err
				}
				if err := invoke(); err == nil {
					t.Fatal("injected interruption did not fail")
				}
				h.locker.assert = nil
				h.states.beforeCAS = nil
				ledger, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
				if err != nil || ledger == nil || !ledger.Status.Terminal() {
					t.Fatalf("ledger=%+v err=%v", ledger, err)
				}
				path := filepath.Join(h.paths.SessionsRoot(), testSessionID, "records", "login", "rounds", started.Round.ID, "round.json")
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				definition, err := h.store.ReadRecordDefinition(testSessionID, "login")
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
				if err := invoke(); err != nil {
					t.Fatal(err)
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(before) != string(after) {
					t.Fatal("retry rewrote committed terminal facts")
				}
				definition, err = h.store.ReadRecordDefinition(testSessionID, "login")
				if err != nil {
					t.Fatal(err)
				}
				ledgers, err := h.store.ListRounds(testSessionID, "login")
				if err != nil {
					t.Fatal(err)
				}
				if definition.RoundCount != 1 || len(ledgers) != 1 || definition.LastRoundID == nil || *definition.LastRoundID != started.Round.ID || h.currentState().(*session.RunningState).ActiveRound != nil {
					t.Fatalf("definition=%+v ledgers=%+v state=%+v", definition, ledgers, h.currentState())
				}
				if ledger.Cleanup.RecordRules != store.RoundCleanupVerified {
					t.Fatalf("cleanup=%+v", ledger.Cleanup)
				}
				_, _, err = h.useCase.RemoveRecord(context.Background(), RemoveRecordInput{Name: "login"})
				assertCode(t, err, CodeRecordHasRounds)
			})
		}
	}
}

// TestAbortTerminalRetryDoesNotRepeatCleanup 终态已提交后只补本地事务，不让新一次健康故障卡住恢复。
func TestAbortTerminalRetryDoesNotRepeatCleanup(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	h.startRound(t, "login")
	h.states.beforeCAS = func(next session.State) error {
		if next.(*session.RunningState).ActiveRound == nil {
			return errors.New("pointer interrupted")
		}
		return nil
	}
	_, _, _, err := h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err == nil {
		t.Fatal("expected pointer interruption")
	}
	h.states.beforeCAS = nil
	h.runtime.healthyErr = errors.New("runtime now unreachable")
	h.materializer.calls = nil
	_, _, _, err = h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.materializer.calls) != 0 {
		t.Fatalf("cleanup repeated=%v", h.materializer.calls)
	}
}
