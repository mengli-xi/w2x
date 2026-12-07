package create

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"w2x/internal/session"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// seedFixedNonce 是 seed 计划使用的 identity nonce（43 字符 base64url）。
var seedFixedNonce = strings.Repeat("a", 43)

// seedLockOperationID 是 seed 辅助使用的固定 operation ID。
const seedLockOperationID = "60000000-0000-4000-8000-0000000000ff"

// seedMetadataPID 是 seed metadata 记录的 PID；与 fake Start 使用的 4242 区分，便于单独配置其身份。
const seedMetadataPID = 4240

// seedCreatingRecord 写入 reserved name 记录与初始 creating state。
func seedCreatingRecord(t *testing.T, h *harness, name, digest string, profiles ...*session.ProfileSelection) (string, *session.CreatingState) {
	t.Helper()
	sessionID, err := h.newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	operationID, err := h.newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource(name), lock.OperationSessionNew, operationID)
	if err != nil {
		t.Fatalf("acquire name lock: %v", err)
	}
	defer h.locks.Release(nameLock)
	record := session.NewNameRecord(name, sessionID, operationID, h.clock)
	if err := h.repo.CreateNameRecord(nameLock, record); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	intent := seededIntent(t, name, digest)
	incarnationID, err := h.newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	bindingID, err := h.newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	// creating state 的 plan 使用 canonical workspace（realpath），与生产 new 一致。
	canonical, err := workspace.OSIdentity{Cwd: func() (string, error) { return h.workdir, nil }}.Current()
	if err != nil {
		t.Fatalf("workspace identity: %v", err)
	}
	var selection *session.ProfileSelection
	if len(profiles) > 0 {
		selection = profiles[0]
	}
	state, err := session.NewCreatingState(session.NewCreatingInput{
		ID:   sessionID,
		Name: name,
		Operation: session.CreatingOperation{
			Profiles:                selection,
			Kind:                    "new",
			OperationID:             operationID,
			IncarnationID:           incarnationID,
			NormalizedOptionsDigest: digest,
			AutoAttachPlan: session.AutoAttachPlan{
				OperationID:   operationID,
				BindingID:     bindingID,
				Cwd:           canonical.Path,
				BindingRoot:   canonical.Path,
				WorkspaceHash: canonical.Hash,
			},
		},
		LaunchIntent: intent,
		Clock:        h.clock,
	})
	if err != nil {
		t.Fatalf("NewCreatingState: %v", err)
	}
	if err := h.repo.CreateState(nameLock, state); err != nil {
		t.Fatalf("CreateState: %v", err)
	}
	return sessionID, state
}

// seedRetiredCandidates 在 reserved creating state 上追加历史退休摘要。
//
// 这些摘要代表“上一次调用里已经在 milestone 之前碰撞并清理完成”的 candidate；恢复路径必须把它们当成
// 历史证据，而不是本次调用的尝试预算。
func seedRetiredCandidates(t *testing.T, h *harness, sessionID string, count int) {
	t.Helper()
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionNew, seedLockOperationID)
	if err != nil {
		t.Fatalf("acquire session lock: %v", err)
	}
	defer h.locks.Release(sessionLock)
	state, err := h.repo.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState: %v err=%v", state, err)
	}
	creating, ok := state.(*session.CreatingState)
	if !ok {
		t.Fatalf("state = %T, want creating", state)
	}
	meta := creating.Meta
	meta.Revision = creating.Revision + 1
	meta.UpdatedAt = session.FormatTimestamp(h.clock.Now())
	retired := make([]session.RetiredCandidate, 0, count)
	for index := 0; index < count; index++ {
		retired = append(retired, session.RetiredCandidate{
			CandidateID: fmt.Sprintf("cand-history-%04d", index),
			Index:       index,
			Port:        18070 + index,
			Storage:     fmt.Sprintf("w2x-go1-%s-%032x", sessionID, index+1),
			ReasonCode:  "port-collision",
			RetiredAt:   session.FormatTimestamp(h.clock.Now()),
		})
	}
	next := &session.CreatingState{
		Meta:              meta,
		Status:            session.StatusCreating,
		Stage:             session.StageReserved,
		Operation:         creating.Operation,
		RetiredCandidates: retired,
		FailureAudit:      creating.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, creating.Revision, next); err != nil {
		t.Fatalf("CompareAndSwapState(retired): %v", err)
	}
}

// seededIntent 构造与 seed digest 匹配的启动意图。
func seededIntent(t *testing.T, name, digest string) session.LaunchIntent {
	t.Helper()
	validated, err := validateInput(Input{Name: name, GlobalPlugins: true})
	if err != nil {
		t.Fatalf("validateInput: %v", err)
	}
	if digest == "" {
		return validated.intent
	}
	return validated.intent
}

// seededDigest 返回默认输入的规范化摘要。
func seededDigest(t *testing.T, name string) string {
	t.Helper()
	validated, err := validateInput(Input{Name: name, GlobalPlugins: true})
	if err != nil {
		t.Fatalf("validateInput: %v", err)
	}
	return validated.digest
}

// seedPlan 构造与 seed state 匹配的启动计划。
func seedPlan(t *testing.T, h *harness, sessionID string, port int) plan.Plan {
	t.Helper()
	built, err := plan.Build(plan.Options{
		Paths:            h.paths,
		Installation:     h.installation,
		SessionID:        sessionID,
		StorageSuffix:    "0123456789abcdef0123456789abcdef",
		CandidateID:      "seed-candidate",
		Port:             port,
		RequestCacheSize: 3000,
		IdentityNonce:    seedFixedNonce,
		Plugins:          plan.PluginInput{AllowGlobal: true},
		SourceEnv:        []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("plan.Build: %v", err)
	}
	return built
}

// seedCandidate 把 creating state 推进到指定 candidate 阶段，并按阶段写完真实 artifacts。
//
// withMetadata 控制是否写入 canonical Starting metadata（模拟 spawn 已写出 ownership 证据）。
func seedCandidate(t *testing.T, h *harness, sessionID, name, digest string, stage session.CandidateStage, withMetadata bool) plan.Plan {
	t.Helper()
	p := seedPlan(t, h, sessionID, 18099)
	if err := proc.EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	if err := proc.WriteConfig(p); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionNew, seedLockOperationID)
	if err != nil {
		t.Fatalf("acquire session lock: %v", err)
	}
	defer h.locks.Release(sessionLock)
	state, err := h.repo.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState: %v err=%v", state, err)
	}
	creating := state.(*session.CreatingState)
	candidatePlan := candidatePlanFrom(p, 0)
	preparedAt := h.now()
	planned := &session.CandidateAttempt{
		Stage:      session.CandidateStagePlanned,
		Plan:       candidatePlan,
		PreparedAt: preparedAt,
	}
	creating = mustCAS(t, h, sessionLock, creating, session.StageCandidatePlanned, planned)
	if stage == session.CandidateStagePlanned {
		return p
	}
	spawnedAt := h.now()
	started := &session.CandidateAttempt{
		Stage:      session.CandidateStageSpawnStarted,
		Plan:       candidatePlan,
		PreparedAt: preparedAt,
		SpawnedAt:  &spawnedAt,
	}
	creating = mustCAS(t, h, sessionLock, creating, session.StageSpawnStarted, started)
	if withMetadata {
		if err := writeFakeMetadata(p); err != nil {
			t.Fatalf("write metadata: %v", err)
		}
		if err := os.MkdirAll(p.StorageDir, 0o700); err != nil {
			t.Fatalf("mkdir storage: %v", err)
		}
	}
	if stage == session.CandidateStageSpawnStarted {
		return p
	}
	apiPID := seedMetadataPID
	processStartID := "linux-proc-v1:0b6a2f7e-1d7e-4b1c-8d1e-2f3a4b5c6d7e:" + strconv.Itoa(seedMetadataPID)
	metadata := startingMetadata(plan.StartingMetadata{
		Main: p.ExpectedMain, Storage: p.Storage, PID: seedMetadataPID, HasPID: true,
	})
	observed := &session.CandidateAttempt{
		Stage:          session.CandidateStageSpawnObserved,
		Plan:           candidatePlan,
		PreparedAt:     preparedAt,
		SpawnedAt:      &spawnedAt,
		Metadata:       metadata,
		APIPID:         &apiPID,
		ProcessStartID: &processStartID,
	}
	creating = mustCAS(t, h, sessionLock, creating, session.StageSpawnObserved, observed)
	if stage == session.CandidateStageSpawnObserved {
		return p
	}
	preflight := &session.VerifiedPreflight{
		Version:         "2.10.9",
		APIPID:          apiPID,
		ProcessStartID:  processStartID,
		Metadata:        *metadata,
		Discovered:      []session.DiscoveredPlugin{},
		DisabledPlugins: map[string]bool{},
		ObservedAt:      h.now(),
	}
	checkpoint := &session.CandidateAttempt{
		Stage:      session.CandidateStagePreflight,
		Plan:       candidatePlan,
		PreparedAt: preparedAt,
		SpawnedAt:  &spawnedAt,
		Preflight:  preflight,
	}
	mustCAS(t, h, sessionLock, creating, session.StagePreflight, checkpoint)
	return p
}

// mustCAS 用 repository 的 revision CAS 推进 seed state。
func mustCAS(
	t *testing.T,
	h *harness,
	sessionLock *lock.Handle,
	current *session.CreatingState,
	stage session.CreationStage,
	candidate *session.CandidateAttempt,
) *session.CreatingState {
	t.Helper()
	meta := current.Meta
	meta.Revision = current.Revision + 1
	meta.UpdatedAt = session.FormatTimestamp(h.clock.Now())
	if meta.UpdatedAt < current.UpdatedAt {
		meta.UpdatedAt = current.UpdatedAt
	}
	next := &session.CreatingState{
		Meta:              meta,
		Status:            session.StatusCreating,
		Stage:             stage,
		Operation:         current.Operation,
		Candidate:         candidate,
		RetiredCandidates: current.RetiredCandidates,
		FailureAudit:      current.FailureAudit,
	}
	if next.RetiredCandidates == nil {
		next.RetiredCandidates = []session.RetiredCandidate{}
	}
	if err := h.repo.CompareAndSwapState(sessionLock, current.Revision, next); err != nil {
		t.Fatalf("CompareAndSwapState(%s): %v", stage, err)
	}
	return next
}

// seedNeedsRecovery 直接发布一个 origin=new 的 needs-recovery 状态。
func seedNeedsRecovery(t *testing.T, h *harness, name string) {
	t.Helper()
	sessionID, state := seedCreatingRecord(t, h, name, seededDigest(t, name))
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionNew, state.Operation.OperationID)
	if err != nil {
		t.Fatalf("acquire session lock: %v", err)
	}
	defer h.locks.Release(sessionLock)
	meta := state.Meta
	meta.Revision = state.Revision + 1
	meta.UpdatedAt = session.FormatTimestamp(h.clock.Now())
	residualPID := 4242
	next := &session.RecoveringNewState{
		Meta:      meta,
		Status:    session.StatusNeedsRecovery,
		Origin:    session.RecoveryOriginNew,
		Operation: state.Operation,
		// reserved + 无 candidate 是最小的 schema 合法形状：residual 与 priorError 已足够表达
		// “上一次创建失败且未清理干净”。
		Stage:             session.StageReserved,
		Candidate:         nil,
		RetiredCandidates: []session.RetiredCandidate{},
		PriorError: session.PriorError{
			Category: "operational",
			Code:     CodeStartTimeout,
			Message:  "Whistle did not become ready before the startup deadline",
			Details:  map[string]any{},
		},
		Residuals: []session.Residual{
			{Kind: session.ResidualProcess, ReasonCode: "main-still-alive", PID: &residualPID},
		},
		FailureAudit: []session.FailureAuditEntry{},
	}
	if err := h.repo.CompareAndSwapState(sessionLock, state.Revision, next); err != nil {
		t.Fatalf("CompareAndSwapState(needs-recovery): %v", err)
	}
}

// seedRunningWithReservedName 发布 running state，但 name 记录仍停在 reserved（崩溃窗口）。
func seedRunningWithReservedName(t *testing.T, h *harness, name string) string {
	t.Helper()
	sessionID, state := seedCreatingRecord(t, h, name, seededDigest(t, name))
	p := seedPlan(t, h, sessionID, 18099)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionNew, state.Operation.OperationID)
	if err != nil {
		t.Fatalf("acquire session lock: %v", err)
	}
	defer h.locks.Release(sessionLock)
	current := state
	preparedAt := h.now()
	planned := &session.CandidateAttempt{Stage: session.CandidateStagePlanned, Plan: candidatePlanFrom(p, 0), PreparedAt: preparedAt}
	current = mustCAS(t, h, sessionLock, current, session.StageCandidatePlanned, planned)
	spawnedAt := h.now()
	started := &session.CandidateAttempt{
		Stage: session.CandidateStageSpawnStarted, Plan: planned.Plan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
	}
	current = mustCAS(t, h, sessionLock, current, session.StageSpawnStarted, started)
	apiPID := 4242
	processStartID := "linux-proc-v1:0b6a2f7e-1d7e-4b1c-8d1e-2f3a4b5c6d7e:4242"
	metadata := startingMetadata(plan.StartingMetadata{Main: p.ExpectedMain, Storage: p.Storage, PID: 4242, HasPID: true})
	observed := &session.CandidateAttempt{
		Stage: session.CandidateStageSpawnObserved, Plan: planned.Plan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
		Metadata: metadata, APIPID: &apiPID, ProcessStartID: &processStartID,
	}
	current = mustCAS(t, h, sessionLock, current, session.StageSpawnObserved, observed)
	preflight := &session.VerifiedPreflight{
		Version: "2.10.9", APIPID: apiPID, ProcessStartID: processStartID, Metadata: *metadata,
		Discovered: []session.DiscoveredPlugin{}, DisabledPlugins: map[string]bool{}, ObservedAt: h.now(),
	}
	checkpoint := &session.CandidateAttempt{
		Stage: session.CandidateStagePreflight, Plan: planned.Plan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt, Preflight: preflight,
	}
	current = mustCAS(t, h, sessionLock, current, session.StagePreflight, checkpoint)

	meta := current.Meta
	meta.Revision = current.Revision + 1
	meta.UpdatedAt = session.FormatTimestamp(h.clock.Now())
	storageValue := session.ManagedStorageFromPlan(planned.Plan)
	running := &session.RunningState{
		Meta:    meta,
		Status:  session.StatusRunning,
		Storage: storageValue,
		CurrentRun: session.CurrentRun{
			IncarnationID:    current.Operation.IncarnationID,
			AttemptID:        current.Operation.OperationID,
			CandidateID:      planned.Plan.CandidateID,
			Storage:          storageValue,
			Installation:     planned.Plan.Installation,
			ChildEnvironment: planned.Plan.ChildEnvironment,
			ExpectedMain:     p.ExpectedMain,
			MetadataFile:     p.MetadataFile,
			ErrorFile:        p.ErrorFile,
			IdentityKey:      p.IdentityKey,
			IdentityNonce:    p.IdentityNonce,
			Metadata:         *metadata,
			APIPID:           apiPID,
			ProcessStartID:   processStartID,
			WhistleVersion:   "2.10.9",
			Proxy: session.ProxyAddress{
				BindHost: session.BindHost, Port: p.Port, ControlURL: "http://127.0.0.1:18099",
				LanURLs: []string{}, ObservedAt: preflight.ObservedAt,
			},
			StartedAt: preflight.ObservedAt,
		},
		CreationCommit: nil,
		FailureAudit:   []session.FailureAuditEntry{},
	}
	if err := h.repo.CompareAndSwapState(sessionLock, current.Revision, running); err != nil {
		t.Fatalf("CompareAndSwapState(running): %v", err)
	}
	return sessionID
}
