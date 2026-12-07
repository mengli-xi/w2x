package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/storage"
)

// 固定的 Round 测试事实：账本只保存 identity、序号、起始 revision 与终态。
const (
	testRoundID   = "44444444-4444-4444-8444-444444444444"
	testRoundID2  = "55555555-5555-4555-8555-555555555555"
	testStartedAt = "2026-01-02T00:00:00.000Z"
	testStoppedAt = "2026-01-02T00:00:05.000Z"
	testRoundName = "login"
)

// roundLedgerPath 返回测试期望的 canonical 路径。
func roundLedgerPath(env *testEnv, recordName, roundID string) string {
	return filepath.Join(env.paths.SessionsRoot(), env.session, "records", recordName, "rounds", roundID, "round.json")
}

// seedRecord 发布一个空 Record 定义，让 Round 账本有归属。
func seedRecord(t *testing.T, env *testEnv, recordName string) {
	t.Helper()
	if err := storage.EnsurePrivateChildDirectory(filepath.Join(env.paths.SessionsRoot(), env.session)); err != nil {
		t.Fatalf("ensure session dir: %v", err)
	}
	if _, err := env.store.CreateRecordDefinition(env.session, recordName, testOperationID, testCreatedAt,
		env.handle); err != nil {
		t.Fatalf("CreateRecordDefinition: %v", err)
	}
}

// createRound 创建一条 registering 账本。
func createRound(t *testing.T, env *testEnv, roundID string, sequence int) RoundLedger {
	t.Helper()
	ledger, err := env.store.CreateRound(env.handle, RoundCreateInput{
		SessionID: env.session, RecordName: testRoundName, RoundID: roundID,
		Sequence: sequence, StartedAt: testStartedAt,
		StartSessionRulesRevision: 2, StartRecordRulesRevision: 3,
	})
	if err != nil {
		t.Fatalf("CreateRound(%s): %v", roundID, err)
	}
	return ledger
}

// publishTerminal 写入一条终态。
func publishTerminal(t *testing.T, env *testEnv, roundID string, status RoundTerminalStatus,
	cause RoundTerminationCause, at string) RoundTerminalResult {
	t.Helper()
	result, err := env.store.PublishRoundTerminal(env.handle, RoundTerminalInput{
		SessionID: env.session, RecordName: testRoundName, RoundID: roundID,
		Status: status, Cause: cause, At: at, FinalRecordRulesRevision: 4,
		Cleanup: RoundCleanupVerified,
	})
	if err != nil {
		t.Fatalf("PublishRoundTerminal(%s): %v", roundID, err)
	}
	return result
}

// TestRoundLedgerLifecycle 覆盖创建、激活、终态、计数器与不可再修改。
func TestRoundLedgerLifecycle(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	seedRecord(t, env, testRoundName)

	ledger := createRound(t, env, testRoundID, 1)
	if ledger.Status != RoundStatusRegistering || ledger.StartSessionRulesRevision != 2 ||
		ledger.StartRecordRulesRevision != 3 || ledger.Termination != nil {
		t.Fatalf("ledger = %+v", ledger)
	}
	data, err := os.ReadFile(roundLedgerPath(env, testRoundName, testRoundID))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	for _, fragment := range []string{
		`"schemaVersion":1`, `"id":"` + testRoundID + `"`, `"sessionId":"` + env.session + `"`,
		`"recordName":"login"`, `"sequence":1`, `"status":"registering"`,
		`"startedAt":"` + testStartedAt + `"`, `"stoppedAt":null`,
		`"startSessionRulesRevision":2`, `"startRecordRulesRevision":3`,
		`"finalRecordRulesRevision":null`, `"termination":null`, `"cleanup":null`,
	} {
		if !strings.Contains(string(data), fragment) {
			t.Fatalf("ledger missing %s: %s", fragment, data)
		}
	}
	// 创建幂等：同一 identity 重复创建只返回已有账本。
	again := createRound(t, env, testRoundID, 1)
	if again.Status != RoundStatusRegistering {
		t.Fatalf("repeated create = %+v", again)
	}
	// 激活幂等。
	active, err := env.store.PublishRoundActive(env.handle, env.session, testRoundName, testRoundID)
	if err != nil || active.Status != RoundStatusActive {
		t.Fatalf("PublishRoundActive = %+v, %v", active, err)
	}
	again, err = env.store.PublishRoundActive(env.handle, env.session, testRoundName, testRoundID)
	if err != nil || again.Status != RoundStatusActive {
		t.Fatalf("second PublishRoundActive = %+v, %v", again, err)
	}
	// 终态写入推进计数器。
	result := publishTerminal(t, env, testRoundID, RoundTerminalStopped, RoundTerminationStop, testStoppedAt)
	if !result.Changed || result.RecordAbsent {
		t.Fatalf("result = %+v", result)
	}
	definition, err := env.store.ReadRecordDefinition(env.session, testRoundName)
	if err != nil || definition == nil {
		t.Fatalf("ReadRecordDefinition = %+v, %v", definition, err)
	}
	if definition.RoundCount != 1 || definition.LastRoundID == nil || *definition.LastRoundID != testRoundID ||
		definition.NextSequence != 1 {
		t.Fatalf("definition = %+v", definition)
	}
	// 幂等重试：同样的终态不再改写任何字节。
	before, err := os.ReadFile(roundLedgerPath(env, testRoundName, testRoundID))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	retry := publishTerminal(t, env, testRoundID, RoundTerminalStopped, RoundTerminationStop, testStoppedAt)
	if retry.Changed {
		t.Fatalf("repeated terminal changed the ledger: %+v", retry)
	}
	after, err := os.ReadFile(roundLedgerPath(env, testRoundName, testRoundID))
	if err != nil || string(after) != string(before) {
		t.Fatalf("terminal was rewritten: %v", err)
	}
	// 终态不可再修改：不同结论必须 fail closed。
	if _, err := env.store.PublishRoundTerminal(env.handle, RoundTerminalInput{
		SessionID: env.session, RecordName: testRoundName, RoundID: testRoundID,
		Status: RoundTerminalAborted, Cause: RoundTerminationUserAbort, At: testStoppedAt,
		FinalRecordRulesRevision: 4, Cleanup: RoundCleanupVerified,
	}); err == nil {
		t.Fatal("conflicting terminal was accepted")
	} else {
		assertCode(t, err, CodeCanonicalStateInvalid)
	}
	// 已终态的账本不能再被激活。
	if _, err := env.store.PublishRoundActive(env.handle, env.session, testRoundName, testRoundID); err == nil {
		t.Fatal("terminal round was re-activated")
	}
}

// TestListRoundsOrdersBySequenceDescending 覆盖枚举顺序与 staging 忽略。
func TestListRoundsOrdersBySequenceDescending(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	seedRecord(t, env, testRoundName)
	createRound(t, env, testRoundID, 1)
	createRound(t, env, testRoundID2, 2)
	// 一个未 rename 的 staging 目录不能被当成历史。
	staging := filepath.Join(env.paths.SessionsRoot(), env.session, "records", testRoundName,
		"rounds", roundStagingPrefix+testRoundID)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	ledgers, err := env.store.ListRounds(env.session, testRoundName)
	if err != nil {
		t.Fatalf("ListRounds: %v", err)
	}
	if len(ledgers) != 2 || ledgers[0].ID != testRoundID2 || ledgers[1].ID != testRoundID {
		t.Fatalf("ledgers = %+v", ledgers)
	}
	// 未知的非 UUID 条目 fail closed。
	if err := os.MkdirAll(filepath.Join(filepath.Dir(staging), "not-a-round"), 0o700); err != nil {
		t.Fatalf("mkdir invalid: %v", err)
	}
	if _, err := env.store.ListRounds(env.session, testRoundName); err == nil {
		t.Fatal("invalid entry was ignored")
	} else {
		assertCode(t, err, CodeCanonicalStateInvalid)
	}
}

// TestCleanupPreCommitRoundsRemovesOnlyUnpublishedResidue 覆盖 orphan 清理的精确边界。
func TestCleanupPreCommitRoundsRemovesOnlyUnpublishedResidue(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	seedRecord(t, env, testRoundName)
	createRound(t, env, testRoundID, 1)
	createRound(t, env, testRoundID2, 2)
	if err := env.store.CleanupPreCommitRounds(env.handle, env.session, testRoundName, 2); err != nil {
		t.Fatalf("CleanupPreCommitRounds: %v", err)
	}
	ledgers, err := env.store.ListRounds(env.session, testRoundName)
	if err != nil || len(ledgers) != 1 || ledgers[0].ID != testRoundID {
		t.Fatalf("ledgers = %+v, %v", ledgers, err)
	}
	// 已终态的账本即使序号较小也不能被当成 orphan 删除。
	publishTerminal(t, env, testRoundID, RoundTerminalAborted, RoundTerminationUserAbort, testStoppedAt)
	if err := env.store.CleanupPreCommitRounds(env.handle, env.session, testRoundName, 1); err != nil {
		t.Fatalf("CleanupPreCommitRounds(terminal): %v", err)
	}
	if _, err := env.store.ReadRound(env.session, testRoundName, testRoundID); err != nil {
		t.Fatalf("terminal round was removed: %v", err)
	}
}

// TestPublishRoundTerminalWithoutRecordIsSkipped 覆盖“没有 Record 定义”的跳过语义。
func TestPublishRoundTerminalWithoutRecordIsSkipped(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	result, err := env.store.PublishRoundTerminal(env.handle, RoundTerminalInput{
		SessionID: env.session, RecordName: "missing", RoundID: testRoundID,
		Status: RoundTerminalStopped, Cause: RoundTerminationStop, At: testStartedAt,
		FinalRecordRulesRevision: 0, Cleanup: RoundCleanupVerified,
	})
	if err != nil {
		t.Fatalf("PublishRoundTerminal: %v", err)
	}
	if !result.RecordAbsent || result.Changed {
		t.Fatalf("result = %+v, want absent record without change", result)
	}
	if _, statErr := os.Stat(roundLedgerPath(env, "missing", testRoundID)); !os.IsNotExist(statErr) {
		t.Fatalf("ledger must not be created for absent Record: %v", statErr)
	}
}

// TestPublishRoundTerminalRequiresLedger 覆盖“缺失账本不能凭空写终态”。
func TestPublishRoundTerminalRequiresLedger(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	seedRecord(t, env, testRoundName)
	_, err := env.store.PublishRoundTerminal(env.handle, RoundTerminalInput{
		SessionID: env.session, RecordName: testRoundName, RoundID: testRoundID,
		Status: RoundTerminalAborted, Cause: RoundTerminationSessionKill, At: testStartedAt,
		FinalRecordRulesRevision: 0, Cleanup: RoundCleanupDiscarded,
	})
	if err == nil {
		t.Fatal("terminal without a ledger was accepted")
	}
	assertCode(t, err, CodeCanonicalStateInvalid)
}

// TestRoundInputsAreValidated 覆盖输入校验与锁复核。
func TestRoundInputsAreValidated(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	seedRecord(t, env, testRoundName)
	createRound(t, env, testRoundID, 1)
	cases := map[string]RoundTerminalInput{
		"round-id": {SessionID: env.session, RecordName: testRoundName, RoundID: "round-1",
			Status: RoundTerminalAborted, Cause: RoundTerminationUserAbort, At: testStoppedAt,
			Cleanup: RoundCleanupVerified},
		"status-cause": {SessionID: env.session, RecordName: testRoundName, RoundID: testRoundID,
			Status: RoundTerminalStopped, Cause: RoundTerminationUserAbort, At: testStoppedAt,
			Cleanup: RoundCleanupVerified},
		"cleanup": {SessionID: env.session, RecordName: testRoundName, RoundID: testRoundID,
			Status: RoundTerminalAborted, Cause: RoundTerminationUserAbort, At: testStoppedAt,
			Cleanup: "maybe"},
		"timestamp": {SessionID: env.session, RecordName: testRoundName, RoundID: testRoundID,
			Status: RoundTerminalAborted, Cause: RoundTerminationUserAbort, At: "2026-01-02T00:00:00Z",
			Cleanup: RoundCleanupVerified},
		"empty-cleanup": {SessionID: env.session, RecordName: testRoundName, RoundID: testRoundID,
			Status: RoundTerminalAborted, Cause: RoundTerminationUserAbort, At: testStoppedAt},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := env.store.PublishRoundTerminal(env.handle, input); err == nil {
				t.Fatal("invalid terminal was accepted")
			} else {
				assertCode(t, err, CodeCanonicalStateInvalid)
			}
		})
	}
	// 缺少 session 锁时不写任何文件。
	env.locks.err = os.ErrPermission
	if _, err := env.store.CreateRound(env.handle, RoundCreateInput{
		SessionID: env.session, RecordName: testRoundName, RoundID: testRoundID2,
		Sequence: 2, StartedAt: testStartedAt,
	}); err == nil {
		t.Fatal("create without an owned session lock was accepted")
	}
	if _, statErr := os.Stat(roundLedgerPath(env, testRoundName, testRoundID2)); !os.IsNotExist(statErr) {
		t.Fatalf("ledger must not be created without the session lock: %v", statErr)
	}
}

// TestReadRecordRulesRevisionServesReset 覆盖按精确编号读取 Record Rules。
func TestReadRecordRulesRevisionServesReset(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	seedRecord(t, env, testRoundName)
	set, err := env.store.ReadRecordRulesRevision(env.session, testRoundName, 0)
	if err != nil {
		t.Fatalf("ReadRecordRulesRevision(0): %v", err)
	}
	if len(set.Rules) != 0 {
		t.Fatalf("initial revision = %+v, want empty", set)
	}
	if _, err := env.store.ReadRecordRulesRevision(env.session, testRoundName, 7); err == nil {
		t.Fatal("missing revision was accepted")
	}
}
