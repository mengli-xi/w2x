package session

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

const (
	// fixtureSessionID 是满足 UUID v4 语法的固定 Session ID。
	fixtureSessionID = "550e8400-e29b-41d4-a716-446655440000"
	// fixtureOtherSessionID 是第二个 Session ID，用于冲突/交叉校验用例。
	fixtureOtherSessionID = "550e8400-e29b-41d4-a716-446655440001"
	// fixtureSessionName 是满足公开语法的固定 Session name。
	fixtureSessionName = "ios-login"
	// fixtureOperationID 是创建 operation ID。
	fixtureOperationID = "10000000-0000-4000-8000-000000000001"
	// fixtureStartOperationID 是启动 operation ID。
	fixtureStartOperationID = "10000000-0000-4000-8000-000000000005"
	// fixtureStopOperationID 是停止 operation ID。
	fixtureStopOperationID = "10000000-0000-4000-8000-000000000002"
	// fixtureKillOperationID 是 kill operation ID。
	fixtureKillOperationID = "10000000-0000-4000-8000-000000000003"
	// fixtureRepairOperationID 是能力修复 operation ID。
	fixtureRepairOperationID = "10000000-0000-4000-8000-000000000004"
	// fixtureIncarnationID 是本次运行的 Session incarnation。
	fixtureIncarnationID = "20000000-0000-4000-8000-000000000001"
	// fixtureNextIncarnationID 是重新 start 时使用的新 incarnation。
	fixtureNextIncarnationID = "20000000-0000-4000-8000-000000000003"
	// fixtureNonce 是 identity nonce。
	fixtureNonce = "30000000-0000-4000-8000-000000000001"
	// fixtureBindingID 是 workspace 绑定 UUID。
	fixtureBindingID = "40000000-0000-4000-8000-000000000001"
	// fixtureReceiptID 是 kill 回执 ID。
	fixtureReceiptID = "50000000-0000-4000-8000-000000000001"
	// fixtureCandidateID 是 candidate 标识（不含 UUID 语义）。
	fixtureCandidateID = "candidate-1"
	// fixtureProcessStartID 是 linux scheme 的 birth token。
	fixtureProcessStartID = "linux-proc-v1:eae98c4a-4cbc-4f76-8b97-8a9fe41777d5:1783728000"
	// fixtureRoundID 是 active Round 的不可变 UUID。
	fixtureRoundID = "60000000-0000-4000-8000-000000000001"
	// fixtureRecordName 是 active Round 所属的 Record name。
	fixtureRecordName = "login-case"
	// fixtureRoundGeneration 是 active Round 的 routing generation。
	fixtureRoundGeneration = 2
)

// fixtureTime 是注入时钟的固定“现在”。
var fixtureTime = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

// fixtureNow 是 canonical 格式的 fixtureTime。
var fixtureNow = FormatTimestamp(fixtureTime)

// fixtureLater 是 canonical 格式的“一分钟后”。
var fixtureLater = FormatTimestamp(fixtureTime.Add(time.Minute))

// fixtureDigest 返回一个固定的小写 SHA-256。
func fixtureDigest() string { return strings.Repeat("a", 64) }

// fixtureDigestAt 返回第 n 个确定性的 SHA-256，用于需要多个不同摘要的集合。
func fixtureDigestAt(n int) string {
	return fmt.Sprintf("%064x", n)
}

// fixturePaths 返回临时 HOME 下的 go-v1 路径。
func fixturePaths(t *testing.T) storage.Paths {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	return paths
}

// fixtureFixedClock 是固定时钟。
type fixtureFixedClock struct{ now time.Time }

// Now 返回注入时刻。
func (c fixtureFixedClock) Now() time.Time { return c.now }

// fixtureInstallation 构造一份 schema 合法的安装证据。
func fixtureInstallation() Installation {
	return Installation{
		Version:         "2.10.9",
		StartingVersion: "2.1.3",
		PackageRoot:     "/opt/w2x/go-v1/runtime/whistle/2.10.9",
		CliEntry:        "/opt/w2x/go-v1/runtime/whistle/2.10.9/bin/w2",
		MainEntry:       "/opt/w2x/go-v1/runtime/whistle/2.10.9/lib/index.js",
		NodeExecutable:  "/usr/local/bin/node",
		WhistleDataBase: "/Users/tester/.WhistleAppData",
		WhistleDataRoot: "/Users/tester/.WhistleAppData/w2x",
		CustomDirsRoot:  "/Users/tester/.WhistleAppData/custom_dirs",
	}
}

// fixtureChildEnvironment 构造一份 schema 合法的子进程环境策略。
func fixtureChildEnvironment() ChildEnvironment {
	return ChildEnvironment{
		Version:            1,
		NodeExecutable:     "/usr/local/bin/node",
		WhistleCliEntry:    "/opt/w2x/go-v1/runtime/whistle/2.10.9/bin/w2",
		StartingDataDirEnv: "/opt/w2x/go-v1/runtime/starting",
		StartingExecPath:   "/opt/w2x/go-v1/runtime/starting/index.js",
		WhistleDataBase:    "/Users/tester/.WhistleAppData",
		ClearedKeys:        []string{"HTTP_PROXY"},
		ClearedPrefixes:    []string{"W2X_"},
	}
}

// fixtureMeta 构造共享身份字段。
func fixtureMeta(revision int) Meta {
	return Meta{
		SchemaVersion:       StateSchemaVersion,
		Revision:            revision,
		ID:                  fixtureSessionID,
		Name:                fixtureSessionName,
		Kind:                KindManaged,
		CreationOperationID: fixtureOperationID,
		LaunchIntent: LaunchIntent{
			RequestCache: RequestCacheSetting{Size: DefaultRequestCacheSize, Source: SourceDefault},
			Plugins:      PluginPlan{Mode: PluginModeDefault, Requested: []RequestedPlugin{}},
		},
		Attachments: []Attachment{},
		CreatedAt:   fixtureNow,
		UpdatedAt:   fixtureNow,
	}
}

// fixtureAutoAttachPlan 构造冻结的 workspace 计划。
func fixtureAutoAttachPlan() AutoAttachPlan {
	return AutoAttachPlan{
		OperationID:           fixtureOperationID,
		BindingID:             fixtureBindingID,
		Cwd:                   "/Users/tester/project/app",
		BindingRoot:           "/Users/tester/project",
		WorkspaceHash:         fixtureDigest(),
		ExpectedBindingDigest: nil,
	}
}

// fixtureCreatingOperation 构造创建 operation 证据。
func fixtureCreatingOperation() CreatingOperation {
	port := 8899
	return CreatingOperation{
		Kind:                    "new",
		OperationID:             fixtureOperationID,
		IncarnationID:           fixtureIncarnationID,
		NormalizedOptionsDigest: fixtureDigest(),
		RequestedPort:           &port,
		AutoAttachPlan:          fixtureAutoAttachPlan(),
	}
}

// fixtureStorage 构造 storage 快照。
func fixtureStorage() ManagedStorage {
	return ManagedStorage{
		LogicalStorage:  "w2x-go1-550e8400-e29b-41d4-a716-446655440000-0123456789abcdef0123456789abcdef",
		StorageDir:      "/Users/tester/.WhistleAppData/w2x/550e8400-e29b-41d4-a716-446655440000",
		WhistleDataBase: "/Users/tester/.WhistleAppData",
		WhistleDataRoot: "/Users/tester/.WhistleAppData/w2x",
		CustomDirsRoot:  "/Users/tester/.WhistleAppData/custom_dirs",
	}
}

// fixtureMetadata 构造 Starting metadata 摘要。
func fixtureMetadata() StartingMetadata {
	pid := 4321
	return StartingMetadata{
		Main:    "/opt/w2x/go-v1/runtime/whistle/2.10.9/lib/index.js",
		Storage: fixtureStorage().LogicalStorage,
		PID:     &pid,
	}
}

// fixtureCandidatePlan 构造 candidate 计划。
func fixtureCandidatePlan() CandidatePlan {
	return CandidatePlan{
		CandidateID:      fixtureCandidateID,
		Index:            0,
		Port:             8899,
		Storage:          fixtureStorage().LogicalStorage,
		IdentityKey:      IdentityKey,
		IdentityNonce:    fixtureNonce,
		ConfigPath:       "/Users/tester/.WhistleAppData/w2x/550e8400-e29b-41d4-a716-446655440000/config/rules.json",
		ExpectedMain:     "/opt/w2x/go-v1/runtime/whistle/2.10.9/lib/index.js",
		MetadataFile:     "/Users/tester/.WhistleAppData/w2x/550e8400-e29b-41d4-a716-446655440000/runtime/starting.json",
		ErrorFile:        "/Users/tester/.WhistleAppData/w2x/550e8400-e29b-41d4-a716-446655440000/runtime/starting.err",
		StorageDir:       "/Users/tester/.WhistleAppData/w2x/550e8400-e29b-41d4-a716-446655440000",
		Installation:     fixtureInstallation(),
		ChildEnvironment: fixtureChildEnvironment(),
	}
}

// fixturePreflight 构造已验证的 preflight 证据。
func fixturePreflight() VerifiedPreflight {
	return VerifiedPreflight{
		Version:        "2.10.9",
		APIPID:         4321,
		ProcessStartID: fixtureProcessStartID,
		Metadata:       fixtureMetadata(),
		Discovered: []DiscoveredPlugin{{
			Name:       "whistle-plugin-timeout",
			ModuleName: "whistle-plugin-timeout",
			Version:    "0.1.2",
			Path:       "/Users/tester/.WhistleAppData/plugins/whistle-plugin-timeout",
			Disabled:   false,
		}},
		DisabledPlugins: map[string]bool{"whistle-plugin-timeout": false},
		ObservedAt:      fixtureNow,
	}
}

// fixtureCandidate 构造指定阶段的 candidate 证据。
func fixtureCandidate(stage CandidateStage) CandidateAttempt {
	candidate := CandidateAttempt{Stage: stage, Plan: fixtureCandidatePlan(), PreparedAt: fixtureNow}
	if stage == CandidateStagePlanned {
		return candidate
	}
	spawnedAt := fixtureNow
	candidate.SpawnedAt = &spawnedAt
	if stage == CandidateStageSpawnStarted {
		return candidate
	}
	if stage == CandidateStagePreflight {
		// preflight 阶段把观察证据收敛进 VerifiedPreflight，不再重复顶层 metadata/apiPid。
		preflight := fixturePreflight()
		candidate.Preflight = &preflight
		return candidate
	}
	metadata := fixtureMetadata()
	apiPID := 4321
	processStartID := fixtureProcessStartID
	candidate.Metadata = &metadata
	candidate.APIPID = &apiPID
	candidate.ProcessStartID = &processStartID
	return candidate
}

// fixtureRunFromCandidate 用已验证 candidate 构造运行身份。
//
// attemptID 是产生该 candidate 的 lifecycle operation ID，必须是 run 与 stopped 资源模板里同一个值。
func fixtureRunFromCandidate(
	candidate CandidateAttempt, incarnationID, attemptID string, storageValue ManagedStorage,
) CurrentRun {
	plan := candidate.Plan
	preflight := candidate.Preflight
	requestedPort := plan.Port
	run := CurrentRun{
		IncarnationID:    incarnationID,
		AttemptID:        attemptID,
		CandidateID:      plan.CandidateID,
		RequestedPort:    &requestedPort,
		Storage:          storageValue,
		Installation:     plan.Installation,
		ChildEnvironment: plan.ChildEnvironment,
		ExpectedMain:     plan.ExpectedMain,
		MetadataFile:     plan.MetadataFile,
		ErrorFile:        plan.ErrorFile,
		IdentityKey:      plan.IdentityKey,
		IdentityNonce:    plan.IdentityNonce,
		Metadata:         fixtureMetadata(),
		APIPID:           4321,
		ProcessStartID:   fixtureProcessStartID,
		WhistleVersion:   "2.10.9",
		Proxy: ProxyAddress{
			BindHost:   BindHost,
			Port:       plan.Port,
			ControlURL: fmt.Sprintf("http://127.0.0.1:%d", plan.Port),
			LanURLs:    []string{"http://192.168.1.10:8899"},
			ObservedAt: preflight.ObservedAt,
		},
		StartedAt: preflight.ObservedAt,
	}
	return run
}

// fixtureLastRun 构造上次运行摘要。
func fixtureLastRun() LastRun {
	return LastRun{
		IncarnationID:  fixtureIncarnationID,
		Storage:        fixtureStorage().LogicalStorage,
		WhistleVersion: "2.10.9",
		BindHost:       BindHost,
		Port:           8899,
		LanURLs:        []string{"http://192.168.1.10:8899"},
		StartedAt:      fixtureNow,
		StoppedAt:      fixtureLater,
	}
}

// fixtureCreatingState 构造 reserved 或已发布 candidate 的 creating state。
func fixtureCreatingState(candidate *CandidateAttempt) *CreatingState {
	stage := StageReserved
	if candidate != nil {
		stage = CreationStage(candidate.Stage)
	}
	return &CreatingState{
		Meta:              fixtureMeta(1),
		Status:            StatusCreating,
		Stage:             stage,
		Operation:         fixtureCreatingOperation(),
		Candidate:         candidate,
		RetiredCandidates: []RetiredCandidate{},
		FailureAudit:      []FailureAuditEntry{},
	}
}

// fixtureStartingState 构造 starting state（preflight candidate）。
func fixtureStartingState(stage CandidateStage) *StartingState {
	meta := fixtureMeta(4)
	operationStage := CreationStage(stage)
	return &StartingState{
		Meta:    meta,
		Status:  StatusStarting,
		Storage: fixtureStorage(),
		LastRun: fixtureLastRun(),
		Operation: StartOperation{
			Kind:          "start",
			OperationID:   fixtureStartOperationID,
			IncarnationID: fixtureNextIncarnationID,
			Stage:         operationStage,
		},
		Candidate:         fixtureCandidate(stage),
		RetiredCandidates: []RetiredCandidate{},
		FailureAudit:      []FailureAuditEntry{},
	}
}

// fixtureRunningState 构造与 preflight candidate 自洽的 running state（首次创建产生的 incarnation）。
func fixtureRunningState() *RunningState {
	return fixtureRunningStateFor(fixtureIncarnationID, fixtureOperationID)
}

// fixtureRunningStateFor 用指定 incarnation/attempt 构造 running state。
func fixtureRunningStateFor(incarnationID, attemptID string) *RunningState {
	candidate := fixtureCandidate(CandidateStagePreflight)
	storageValue := fixtureStorage()
	return &RunningState{
		Meta:           fixtureMeta(6),
		Status:         StatusRunning,
		Storage:        storageValue,
		CurrentRun:     fixtureRunFromCandidate(candidate, incarnationID, attemptID, storageValue),
		CreationCommit: nil,
		ActiveRound:    nil,
		FailureAudit:   []FailureAuditEntry{},
	}
}

// fixtureActiveRound 构造指定 phase 的 active Round 指针。
//
// 每个 phase 只携带自己的附加字段，与生产写入方的形状一致；用于编解码与迁移用例。
func fixtureActiveRound(phase RoundPhase) *ActiveRound {
	round := &ActiveRound{
		RoundID:    fixtureRoundID,
		RecordName: fixtureRecordName,
		Generation: fixtureRoundGeneration,
		Phase:      phase,
	}
	switch phase {
	case RoundPhaseRegistering:
		round.StartOperationID = ptr(fixtureStartOperationID)
	case RoundPhaseCompleting:
		round.CompletionCheckpoint = ptr("completion-ready")
	case RoundPhaseAborting:
		round.AbortOwner = ptr(fixtureKillOperationID)
	}
	return round
}

// fixtureRunningStateWithRound 返回带指定 phase open Round 的 running state。
func fixtureRunningStateWithRound(phase RoundPhase) *RunningState {
	state := fixtureRunningState()
	state.ActiveRound = fixtureActiveRound(phase)
	return state
}

// fixtureKillingStateWithRound 返回 commit 时把 open Round fence 成 aborting 的 killing state。
func fixtureKillingStateWithRound() *KillingState {
	state := fixtureKillingState()
	state.Operation.ActiveRound = fixtureActiveRound(RoundPhaseAborting)
	return state
}

// fixtureStopOperation 构造带完整检查点的 stop operation。
func fixtureStopOperation() StopOperation {
	run := fixtureRunFromCandidate(
		fixtureCandidate(CandidateStagePreflight), fixtureIncarnationID, fixtureOperationID, fixtureStorage())
	return StopOperation{
		Kind:        "stop",
		OperationID: fixtureStopOperationID,
		Stage:       StopProofVerified,
		TargetRun:   run,
		Checkpoints: []StoppingStage{StopProofVerified},
	}
}

// fixtureStoppingState 构造 stopping state。
func fixtureStoppingState() *StoppingState {
	return &StoppingState{
		Meta:         fixtureMeta(7),
		Status:       StatusStopping,
		Storage:      fixtureStorage(),
		Operation:    fixtureStopOperation(),
		Residuals:    []Residual{},
		FailureAudit: []FailureAuditEntry{},
	}
}

// fixtureStoppedState 构造与 stop 目标自洽的 stopped state。
func fixtureStoppedState() *StoppedState {
	operation := fixtureStopOperation()
	run := operation.TargetRun
	return &StoppedState{
		Meta:    fixtureMeta(9),
		Status:  StatusStopped,
		Storage: fixtureStorage(),
		LastRun: LastRun{
			IncarnationID:  run.IncarnationID,
			Storage:        run.Storage.LogicalStorage,
			WhistleVersion: run.WhistleVersion,
			BindHost:       run.Proxy.BindHost,
			Port:           run.Proxy.Port,
			LanURLs:        run.Proxy.LanURLs,
			StartedAt:      run.StartedAt,
			StoppedAt:      fixtureLater,
		},
		Resources:    StoppedResourcesFromRun(run),
		ActiveRound:  nil,
		FailureAudit: []FailureAuditEntry{},
	}
}

// fixtureKillingState 构造 killing state。
func fixtureKillingState() *KillingState {
	storageValue := fixtureStorage()
	run := fixtureRunFromCandidate(
		fixtureCandidate(CandidateStagePreflight), fixtureIncarnationID, fixtureOperationID, storageValue)
	return &KillingState{
		Meta:   fixtureMeta(8),
		Status: StatusKilling,
		Operation: KillOperation{
			Kind:        "kill",
			OperationID: fixtureKillOperationID,
			ReceiptID:   fixtureReceiptID,
			Stage:       KillCommitted,
			Target: KillingTarget{
				Kind:    KillTargetAllocated,
				Storage: &storageValue,
				Run:     &run,
			},
			ActiveRound: nil,
			Resources: KillResources{
				Process:           KillResourcePending,
				Sidecars:          KillResourcePending,
				Storage:           KillResourcePending,
				Runtime:           KillResourcePending,
				Operations:        KillResourcePending,
				Config:            KillResourcePending,
				State:             KillResourcePending,
				WorkspaceBindings: KillResourcePending,
			},
		},
		Residuals:    []Residual{},
		FailureAudit: []FailureAuditEntry{},
	}
}

// fixturePriorError 构造一个稳定的 priorError。
func fixturePriorError() PriorError {
	return PriorError{
		Category: "operational",
		Code:     "SESSION_PROCESS_NOT_FOUND",
		Message:  "Whistle process was not found",
		Details:  map[string]any{"stage": "spawn-observed"},
	}
}

// fixtureRecoveringNewState 构造 origin=new 的 needs-recovery。
func fixtureRecoveringNewState(candidate *CandidateAttempt) *RecoveringNewState {
	stage := StageReserved
	if candidate != nil {
		stage = CreationStage(candidate.Stage)
	}
	return &RecoveringNewState{
		Meta:              fixtureMeta(2),
		Status:            StatusNeedsRecovery,
		Origin:            RecoveryOriginNew,
		Operation:         fixtureCreatingOperation(),
		Stage:             stage,
		Candidate:         candidate,
		RetiredCandidates: []RetiredCandidate{},
		PriorError:        fixturePriorError(),
		Residuals:         []Residual{},
		FailureAudit:      []FailureAuditEntry{},
	}
}

// fixtureRecoveringStartState 构造 origin=start 的 needs-recovery。
func fixtureRecoveringStartState() *RecoveringStartState {
	return &RecoveringStartState{
		Meta:              fixtureMeta(5),
		Status:            StatusNeedsRecovery,
		Origin:            RecoveryOriginStart,
		Storage:           fixtureStorage(),
		LastRun:           fixtureLastRun(),
		Operation:         fixtureStartingState(CandidateStagePreflight).Operation,
		Candidate:         fixtureCandidate(CandidateStagePreflight),
		RetiredCandidates: []RetiredCandidate{},
		PriorError:        fixturePriorError(),
		Residuals:         []Residual{},
		FailureAudit:      []FailureAuditEntry{},
	}
}

// fixtureRecoveringStopState 构造 origin=stop 的 needs-recovery。
func fixtureRecoveringStopState() *RecoveringStopState {
	return &RecoveringStopState{
		Meta:         fixtureMeta(8),
		Status:       StatusNeedsRecovery,
		Origin:       RecoveryOriginStop,
		Storage:      fixtureStorage(),
		Operation:    fixtureStopOperation(),
		PriorError:   fixturePriorError(),
		Residuals:    []Residual{},
		FailureAudit: []FailureAuditEntry{},
	}
}

// fixtureAllStates 返回每个 variant 的一份合法样本。
func fixtureAllStates() map[string]State {
	return map[string]State{
		"creating-reserved":   fixtureCreatingState(nil),
		"creating-planned":    fixtureCreatingState(ptr(fixtureCandidate(CandidateStagePlanned))),
		"starting-preflight":  fixtureStartingState(CandidateStagePreflight),
		"running":             fixtureRunningState(),
		"running-registering": fixtureRunningStateWithRound(RoundPhaseRegistering),
		"running-active":      fixtureRunningStateWithRound(RoundPhaseActive),
		"running-completing":  fixtureRunningStateWithRound(RoundPhaseCompleting),
		"running-aborting":    fixtureRunningStateWithRound(RoundPhaseAborting),
		"stopping":            fixtureStoppingState(),
		"stopped":             fixtureStoppedState(),
		"killing":             fixtureKillingState(),
		"killing-aborting":    fixtureKillingStateWithRound(),
		"recovering-new":      fixtureRecoveringNewState(nil),
		"recovering-start":    fixtureRecoveringStartState(),
		"recovering-stop":     fixtureRecoveringStopState(),
	}
}

// ptr 返回值的指针，便于构造可空字段。
func ptr[T any](value T) *T { return &value }

// requireProtocolError 断言稳定错误码。
func requireProtocolError(t *testing.T, err error, code string) *protocol.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", code)
	}
	protocolErr := protocol.FromError(err)
	if protocolErr.Code != code {
		t.Fatalf("code = %s (%v), want %s", protocolErr.Code, err, code)
	}
	return protocolErr
}

// requireStateRoundTrip 断言状态可以编码后再解码成同一个值。
func requireStateRoundTrip(t *testing.T, state State) []byte {
	t.Helper()
	document, err := EncodeState(state)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	decoded, err := DecodeState(document)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	if !reflect.DeepEqual(decoded, state) {
		t.Fatalf("round trip mismatch:\n got %#v\nwant %#v", decoded, state)
	}
	return document
}

// fakeLockAsserter 是可注入的锁复核端口。
type fakeLockAsserter struct {
	// err 非 nil 时 AssertOwned 总是失败。
	err error
	// calls 记录被复核的 handle 数。
	calls int
}

// AssertOwned 模拟锁复核。
func (f *fakeLockAsserter) AssertOwned(*lock.Handle) error {
	f.calls++
	return f.err
}

// fixtureNameLockHandle 构造一个指向 name 资源的 handle 桩。
func fixtureNameLockHandle() *lock.Handle {
	return &lock.Handle{
		Resource:    storage.SessionNameLockResource(fixtureSessionName),
		Operation:   lock.OperationSessionNew,
		OperationID: fixtureOperationID,
		OwnerToken:  "60000000-0000-4000-8000-000000000001",
	}
}

// fixtureSessionLockHandle 构造一个指向 Session 资源的 handle 桩。
func fixtureSessionLockHandle() *lock.Handle {
	return &lock.Handle{
		Resource:    storage.SessionLockResource(fixtureSessionID),
		Operation:   lock.OperationSessionStart,
		OperationID: fixtureOperationID,
		OwnerToken:  "60000000-0000-4000-8000-000000000002",
	}
}

// fixtureRepository 构造带 fake 锁复核的仓库。
func fixtureRepository(t *testing.T, paths storage.Paths, asserter LockAsserter) *Repository {
	t.Helper()
	if asserter == nil {
		asserter = &fakeLockAsserter{}
	}
	repository, err := NewRepository(RepositoryOptions{Paths: paths, Locks: asserter})
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	return repository
}

// seedSession 在临时 HOME 里发布一份 reserved name 记录与 initial state。
func seedSession(t *testing.T, paths storage.Paths) State {
	t.Helper()
	repository := fixtureRepository(t, paths, nil)
	if err := repository.CreateNameRecord(fixtureNameLockHandle(), NewNameRecord(fixtureSessionName, fixtureSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	state := fixtureCreatingState(nil)
	if err := repository.CreateState(fixtureNameLockHandle(), state); err != nil {
		t.Fatalf("CreateState: %v", err)
	}
	return state
}

// requireProcessIdentity 在平台进程数据不可用时跳过真实锁测试。
//
// 受限环境不应把环境限制伪装成产品失败，也不应让真实 adapter 的缺陷被跳过掩盖。
func requireProcessIdentity(t *testing.T) {
	t.Helper()
	observation := process.New(process.Options{}).Observe(1)
	if observation.Status == process.StatusUnknown {
		t.Skipf("platform process identity is unavailable: %s", observation.Reason)
	}
}
