package kill

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	configstore "w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/proc"
)

// 本文件覆盖 kill 与 activeRound 状态模型的接线：
//   - registering/active/aborting 在不可逆 commit 中一并 fence 成 aborting，写 terminal `aborted` 并报告
//     `abortedRounds` 与 `SESSION_ACTIVE_ROUND_ABORTED`；
//   - durable `completing` 先按 normal terminal 收敛再 kill，且不报告 aborted；
//   - aborting fence 之后崩溃，再 kill 能收敛同一条终态。

// requireActiveRoundAbortedWarning 断言结果里恰好一条 abort warning 且带 safe round ID。
func requireActiveRoundAbortedWarning(t *testing.T, warnings []protocol.Warning, roundID string) {
	t.Helper()
	found := 0
	for _, item := range warnings {
		if item.Code != WarningActiveRoundAborted {
			continue
		}
		found++
		if item.Details["roundId"] != roundID {
			t.Fatalf("warning details = %v, want roundId %s", item.Details, roundID)
		}
	}
	if found != 1 {
		t.Fatalf("warning %s count = %d, want 1 (%+v)", WarningActiveRoundAborted, found, warnings)
	}
}

// requireNoActiveRoundAbortedWarning 断言结果没有把 normal terminal 报告成 abort。
func requireNoActiveRoundAbortedWarning(t *testing.T, warnings []protocol.Warning) {
	t.Helper()
	for _, item := range warnings {
		if item.Code == WarningActiveRoundAborted {
			t.Fatalf("unexpected %s warning: %+v", WarningActiveRoundAborted, item)
		}
	}
}

// TestKillAbortsOpenRound 覆盖三种非 completing phase 的 abort 语义。
func TestKillAbortsOpenRound(t *testing.T) {
	for _, phase := range []session.RoundPhase{
		session.RoundPhaseRegistering, session.RoundPhaseActive, session.RoundPhaseAborting,
	} {
		t.Run(string(phase), func(t *testing.T) {
			h := newHarness(t)
			running, _ := h.seedRound("round-abort", phase)
			result, err := h.kill(running.ID, false)
			if err != nil {
				t.Fatalf("kill: %v", err)
			}
			receipt := result.Receipt
			if receipt.Phase != killstore.PhaseCompleted {
				t.Fatalf("phase = %s", receipt.Phase)
			}
			if len(receipt.AbortedRounds) != 1 || receipt.AbortedRounds[0] != roundID {
				t.Fatalf("abortedRounds = %v, want [%s]", receipt.AbortedRounds, roundID)
			}
			requireActiveRoundAbortedWarning(t, result.Warnings, roundID)
			data := Project(result)
			if len(data.AbortedRounds) != 1 || data.AbortedRounds[0] != roundID {
				t.Fatalf("data.abortedRounds = %v", data.AbortedRounds)
			}
			// kill 成功后 config 子树（含 Round 账本）已被删除，state 也不再存在。
			if h.state(running.ID) != nil {
				t.Fatalf("state must be deleted")
			}
			if _, present := h.readRoundLedger(running.ID); present {
				t.Fatalf("round ledger must be removed with the config subtree")
			}
			// 幂等 retry 仍报告同一次 abort，不伪造新的 deletion event。
			retry, retryErr := h.kill(running.ID, false)
			if retryErr != nil {
				t.Fatalf("retry: %v", retryErr)
			}
			if retry.Changed {
				t.Fatalf("retry must not change anything")
			}
			requireActiveRoundAbortedWarning(t, retry.Warnings, roundID)
		})
	}
}

// TestKillWritesAbortedRoundTerminal 用进程批次失败把现场停在“commit 之后、资源删除之前”，
// 断言 Round 终态账本与 killing 快照的指针清除都已经 durable。
func TestKillWritesAbortedRoundTerminal(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRound("round-ledger", session.RoundPhaseActive)
	// 让 process 批次无法证明完成：kill 在 commit 之后返回 SESSION_KILL_INCOMPLETE。
	h.process.setStopResult(proc.StopResult{Proven: true, Complete: false, MainPID: seedPID})
	_, err := h.kill(running.ID, false)
	pe := h.requireCode(err, CodeKillIncomplete)
	if pe.Details["pendingStep"] != string(killstore.StepProcess) {
		t.Fatalf("pendingStep = %v", pe.Details["pendingStep"])
	}
	state, ok := h.state(running.ID).(*session.KillingState)
	if !ok {
		t.Fatalf("state = %T, want killing", h.state(running.ID))
	}
	if state.Operation.ActiveRound != nil {
		t.Fatalf("killing snapshot must be cleared after the terminal was written: %+v", state.Operation.ActiveRound)
	}
	ledger, present := h.readRoundLedger(running.ID)
	if !present {
		t.Fatalf("round ledger must exist after the terminal was written")
	}
	if ledger["status"] != "aborted" {
		t.Fatalf("ledger status = %v, want aborted", ledger["status"])
	}
	termination, _ := ledger["termination"].(map[string]any)
	if termination["cause"] != "session-kill" {
		t.Fatalf("termination = %v", termination)
	}
	if ledger["id"] != roundID || ledger["recordName"] != roundRecordName ||
		ledger["sessionId"] != running.ID || ledger["sequence"] != float64(1) {
		t.Fatalf("ledger identity = %+v", ledger)
	}
	cleanup, _ := ledger["cleanup"].(map[string]any)
	if cleanup["recordRules"] != "discarded-with-session" {
		t.Fatalf("cleanup = %v, want discarded-with-session", ledger["cleanup"])
	}
	receipt, lookupErr := h.store.Lookup(running.ID)
	if lookupErr != nil || receipt == nil {
		t.Fatalf("Lookup: %v %v", receipt, lookupErr)
	}
	if len(receipt.AbortedRounds) != 1 || receipt.AbortedRounds[0] != roundID {
		t.Fatalf("receipt.abortedRounds = %v", receipt.AbortedRounds)
	}
	// 预算恢复后继续：不再重复写终态，也不会因为缺失 Round 引用卡住。
	h.process.setStopResult(proc.StopResult{Complete: true, Proven: true, MainPID: seedPID})
	retry := h.newUseCase()
	h.deps.Limits = DefaultLimits()
	h.useCase = retry
	result, retryErr := h.kill(running.ID, false)
	if retryErr != nil {
		t.Fatalf("retry: %v", retryErr)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted {
		t.Fatalf("phase = %s", result.Receipt.Phase)
	}
	requireActiveRoundAbortedWarning(t, result.Warnings, roundID)
}

// TestKillCompletingRoundSettlesNormalTerminal 覆盖 durable completing：先完成正常终态再 kill。
func TestKillCompletingRoundSettlesNormalTerminal(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRound("round-completing", session.RoundPhaseCompleting)
	h.process.setStopResult(proc.StopResult{Proven: true, Complete: false, MainPID: seedPID})
	_, err := h.kill(running.ID, false)
	pe := h.requireCode(err, CodeKillIncomplete)
	if pe.Details["sessionId"] != running.ID {
		t.Fatalf("details = %v", pe.Details)
	}
	state, ok := h.state(running.ID).(*session.KillingState)
	if !ok {
		t.Fatalf("state = %T, want killing", h.state(running.ID))
	}
	// completing 已取得 normal terminal fence：killing 快照里不再带指针，也没有被改成 aborting。
	if state.Operation.ActiveRound != nil {
		t.Fatalf("killing snapshot must not carry the completed round: %+v", state.Operation.ActiveRound)
	}
	ledger, present := h.readRoundLedger(running.ID)
	if !present {
		t.Fatalf("round ledger must exist")
	}
	if ledger["status"] != "stopped" {
		t.Fatalf("ledger status = %v, want stopped", ledger["status"])
	}
	termination, _ := ledger["termination"].(map[string]any)
	if termination["cause"] != "stop" {
		t.Fatalf("termination = %v", termination)
	}
	receipt, lookupErr := h.store.Lookup(running.ID)
	if lookupErr != nil || receipt == nil {
		t.Fatalf("Lookup: %v %v", receipt, lookupErr)
	}
	if len(receipt.AbortedRounds) != 0 {
		t.Fatalf("completing round must not be reported as aborted: %v", receipt.AbortedRounds)
	}
	// 继续完成 kill 后结果里也不能出现 abort warning。
	h.process.setStopResult(proc.StopResult{Complete: true, Proven: true, MainPID: seedPID})
	h.useCase = h.newUseCase()
	result, retryErr := h.kill(running.ID, false)
	if retryErr != nil {
		t.Fatalf("retry: %v", retryErr)
	}
	requireNoActiveRoundAbortedWarning(t, result.Warnings)
	if len(result.Receipt.AbortedRounds) != 0 {
		t.Fatalf("abortedRounds = %v", result.Receipt.AbortedRounds)
	}
	if _, present := h.readRoundLedger(running.ID); present {
		t.Fatalf("round ledger must be removed with the config subtree")
	}
}

// TestKillConvergesAfterAbortingCrash 覆盖 aborting fence 之后崩溃，再 kill 收敛同一条终态。
func TestKillConvergesAfterAbortingCrash(t *testing.T) {
	h := newHarness(t)
	killing, receipt, _ := h.seedKillingRunningAbortingRound("round-crash", killingProgress{process: true})
	if killing.Operation.ActiveRound == nil || killing.Operation.ActiveRound.Phase != session.RoundPhaseAborting {
		t.Fatalf("seed must carry an aborting snapshot: %+v", killing.Operation.ActiveRound)
	}
	if len(receipt.AbortedRounds) != 1 {
		t.Fatalf("receipt.abortedRounds = %v", receipt.AbortedRounds)
	}
	seeded, present := h.readRoundLedger(killing.ID)
	if !present || seeded["status"] == "aborted" {
		t.Fatalf("seed must leave a non-terminal ledger: %+v", seeded)
	}
	result, err := h.kill(killing.ID, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted {
		t.Fatalf("phase = %s", result.Receipt.Phase)
	}
	requireActiveRoundAbortedWarning(t, result.Warnings, roundID)
	if h.state(killing.ID) != nil {
		t.Fatalf("state must be deleted")
	}
	if _, present := h.readRoundLedger(killing.ID); present {
		t.Fatalf("round ledger must be removed with the config subtree")
	}
	if _, statErr := os.Stat(filepath.Join(h.paths.SessionsRoot(), killing.ID)); !os.IsNotExist(statErr) {
		t.Fatalf("session directory must be removed: %v", statErr)
	}
}

// TestKillRoundLedgerConflictBlocksRemoval 覆盖“账本已是另一个终态”时的 fail closed。
//
// 已存在的 Round 终态不能被第二次 kill 覆盖：宁可停在 killing 让下一次重试排查，也不能改写成
// 另一条历史。
func TestKillRoundLedgerConflictBlocksRemoval(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRound("round-conflict", session.RoundPhaseActive)
	// 手工写一条与本次结论不同的终态（模拟另一条 writer 已经收敛过）。
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(running.ID),
		lock.OperationRulesMutate, running.CreationOperationID)
	if err != nil {
		t.Fatalf("acquire session lock: %v", err)
	}
	if _, err := h.rounds.PublishRoundTerminal(sessionLock, configstore.RoundTerminalInput{
		SessionID:                running.ID,
		RecordName:               roundRecordName,
		RoundID:                  roundID,
		Status:                   configstore.RoundTerminalStopped,
		Cause:                    configstore.RoundTerminationStop,
		At:                       h.now(),
		FinalRecordRulesRevision: 0,
		Cleanup:                  configstore.RoundCleanupVerified,
	}); err != nil {
		t.Fatalf("PublishRoundTerminal(seed): %v", err)
	}
	_ = h.locks.Release(sessionLock)
	_, killErr := h.kill(running.ID, false)
	pe := h.requireCode(killErr, CodeKillIncomplete)
	if pe.Details["pendingStep"] != string(killstore.StepProcess) {
		t.Fatalf("pendingStep = %v", pe.Details["pendingStep"])
	}
	state, ok := h.state(running.ID).(*session.KillingState)
	if !ok {
		t.Fatalf("state = %T, want killing", h.state(running.ID))
	}
	if state.Operation.ActiveRound == nil {
		t.Fatalf("killing snapshot must keep the fence evidence until the terminal is written")
	}
	if h.process.stopCount() != 0 {
		t.Fatalf("failed round terminalization must not signal")
	}
	ledger, present := h.readRoundLedger(running.ID)
	if !present || ledger["status"] != "stopped" {
		t.Fatalf("existing terminal must be preserved: %+v", ledger)
	}
}

// TestKillResumesAfterLedgerWrittenButPointerKept 覆盖“终态已写、指针 CAS 之前崩溃”的现场。
//
// 账本时间锚定 durable 时间（completing fence / kill commit 的 updatedAt），因此重试写出完全相同的
// 字节：不会因为时钟前进而与已有终态冲突，也不会永久卡在 killing。
func TestKillResumesAfterLedgerWrittenButPointerKept(t *testing.T) {
	t.Run("completing", func(t *testing.T) {
		h := newHarness(t)
		running, _ := h.seedRound("ledger-crash-completing", session.RoundPhaseCompleting)
		write := func() {
			sessionLock, err := h.locks.Acquire(storage.SessionLockResource(running.ID),
				lock.OperationRulesMutate, running.CreationOperationID)
			if err != nil {
				t.Fatalf("acquire session lock: %v", err)
			}
			defer func() { _ = h.locks.Release(sessionLock) }()
			if _, err := h.rounds.PublishRoundTerminal(sessionLock, configstore.RoundTerminalInput{
				SessionID:                running.ID,
				RecordName:               roundRecordName,
				RoundID:                  roundID,
				Status:                   configstore.RoundTerminalStopped,
				Cause:                    configstore.RoundTerminationStop,
				At:                       running.UpdatedAt,
				FinalRecordRulesRevision: 0,
				Cleanup:                  configstore.RoundCleanupDiscarded,
			}); err != nil {
				t.Fatalf("PublishRoundTerminal(seed): %v", err)
			}
		}
		write()
		result, err := h.kill(running.ID, false)
		if err != nil {
			t.Fatalf("kill: %v", err)
		}
		requireNoActiveRoundAbortedWarning(t, result.Warnings)
		if len(result.Receipt.AbortedRounds) != 0 {
			t.Fatalf("abortedRounds = %v", result.Receipt.AbortedRounds)
		}
		// 时钟继续前进也不影响已经收敛的终态。
		h.clock.advance(time.Minute)
		h.useCase = h.newUseCase()
		if _, retryErr := h.kill(running.ID, false); retryErr != nil {
			t.Fatalf("idempotent retry: %v", retryErr)
		}
	})
	t.Run("aborting", func(t *testing.T) {
		h := newHarness(t)
		killing, _, _ := h.seedKillingRunningAbortingRound("ledger-crash-aborting", killingProgress{process: true})
		sessionLock, err := h.locks.Acquire(storage.SessionLockResource(killing.ID),
			lock.OperationRulesMutate, killing.CreationOperationID)
		if err != nil {
			t.Fatalf("acquire session lock: %v", err)
		}
		if _, err := h.rounds.PublishRoundTerminal(sessionLock, configstore.RoundTerminalInput{
			SessionID:                killing.ID,
			RecordName:               roundRecordName,
			RoundID:                  roundID,
			Status:                   configstore.RoundTerminalAborted,
			Cause:                    configstore.RoundTerminationSessionKill,
			At:                       killing.UpdatedAt,
			FinalRecordRulesRevision: 0,
			Cleanup:                  configstore.RoundCleanupDiscarded,
		}); err != nil {
			t.Fatalf("PublishRoundTerminal(seed): %v", err)
		}
		_ = h.locks.Release(sessionLock)
		h.clock.advance(time.Minute)
		result, killErr := h.kill(killing.ID, false)
		if killErr != nil {
			t.Fatalf("kill: %v", killErr)
		}
		requireActiveRoundAbortedWarning(t, result.Warnings, roundID)
		if h.state(killing.ID) != nil {
			t.Fatalf("state must be deleted")
		}
	})
}
