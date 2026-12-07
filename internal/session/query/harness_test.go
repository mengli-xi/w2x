package query

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// 测试固定的运行身份事实。它们只用于构造 plan 一致的 durable state，不代表任何真实实例。
const (
	seedSuffix    = "0123456789abcdef0123456789abcdef"
	seedNonce     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	seedPID       = 4242
	seedNow       = "2026-11-20T10:00:00.000Z"
	seedLater     = "2026-11-20T10:05:00.000Z"
	seedVersion   = "2.10.9"
	seedStartID   = "linux-proc-v1:11111111-1111-1111-1111-111111111111:7"
	seedCacheSize = 3000
)

// fixedClock 是固定时钟：查询输出的 observedAt 因此可预期。
type fixedClock struct{ now time.Time }

// Now 返回固定时刻。
func (c fixedClock) Now() time.Time { return c.now }

// openLocks 是只读用例的锁断言端口。
//
// 查询路径不应获取任何 mutation 锁；这里只满足 Repository 的构造要求，任何真实加锁尝试都不会发生。
type openLocks struct{}

// AssertOwned 总是通过。
func (openLocks) AssertOwned(*lock.Handle) error { return nil }

// stubProcess 满足 provision.Deps 的进程端口要求。
//
// 查询只用 PlanFromRun（纯派生）与注入的 Prover，绝不会调用这些方法；调用即说明越界。
type stubProcess struct{}

// EnsureRuntimeDirs 不应被调用。
func (stubProcess) EnsureRuntimeDirs(plan.Plan) error { return fmt.Errorf("unexpected process call") }

// CheckCandidateArtifactsAbsent 不应被调用。
func (stubProcess) CheckCandidateArtifactsAbsent(plan.Plan) error {
	return fmt.Errorf("unexpected process call")
}

// WriteConfig 不应被调用。
func (stubProcess) WriteConfig(plan.Plan) error { return fmt.Errorf("unexpected process call") }

// ReadStartingMetadata 不应被调用。
func (stubProcess) ReadStartingMetadata(plan.Plan) (plan.StartingMetadata, bool, error) {
	return plan.StartingMetadata{}, false, fmt.Errorf("unexpected process call")
}

// LegacyMetadataPresent 不应被调用。
func (stubProcess) LegacyMetadataPresent(plan.Plan) (bool, error) {
	return false, fmt.Errorf("unexpected process call")
}

// Start 不应被调用。
func (stubProcess) Start(context.Context, plan.Plan) (proc.ProcessResult, error) {
	return proc.ProcessResult{}, fmt.Errorf("unexpected process call")
}

// AwaitPortOwnership 不应被调用。
func (stubProcess) AwaitPortOwnership(context.Context, plan.Plan, *control.Client) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	return proc.OwnershipProbe{}, &proc.HandshakeFailure{Kind: proc.HandshakeAPIIncompatible}
}

// Preflight 不应被调用。
func (stubProcess) Preflight(
	context.Context, plan.Plan, *control.Client, proc.OwnershipProbe,
) (proc.HandshakeObservation, *proc.HandshakeFailure) {
	return proc.HandshakeObservation{}, &proc.HandshakeFailure{Kind: proc.HandshakeAPIIncompatible}
}

// Stop 不应被调用。
func (stubProcess) Stop(context.Context, plan.Plan, *control.Client) (proc.StopResult, error) {
	return proc.StopResult{}, fmt.Errorf("unexpected process call")
}

// controlFacts 是可编程的 control 服务端事实（查询只读 get-data）。
type controlFacts struct {
	mu           sync.Mutex
	capabilities map[string]any
	requests     int
	// failGetData 让 get-data 返回 500，用于覆盖 CONTROL_API_INCOMPATIBLE。
	failGetData bool
}

// setFailGetData 切换 get-data 失败模式。
func (f *controlFacts) setFailGetData(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failGetData = fail
}

// setCapabilities 覆盖 get-data 字段。
func (f *controlFacts) setCapabilities(overrides map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.capabilities = overrides
}

// requestCount 返回已收到的请求数。
func (f *controlFacts) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// handler 返回 control handler。
func (f *controlFacts) handler() http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		f.mu.Lock()
		f.requests++
		overrides := map[string]any{}
		for key, value := range f.capabilities {
			overrides[key] = value
		}
		fail := f.failGetData
		f.mu.Unlock()
		response.Header().Set("Content-Type", "application/json")
		if request.URL.Path != "/cgi-bin/get-data" {
			response.WriteHeader(http.StatusNotFound)
			return
		}
		if fail {
			response.WriteHeader(http.StatusInternalServerError)
			return
		}
		payload := map[string]any{
			"ec":                     0,
			"server":                 map[string]any{"multiEnv": false},
			"disabledPlugins":        map[string]any{},
			"plugins":                map[string]any{},
			"interceptHttpsConnects": true,
			"allowMultipleChoice":    true,
			"disabledAllRules":       false,
			"disabledAllPlugins":     false,
		}
		for key, value := range overrides {
			payload[key] = value
		}
		_ = json.NewEncoder(response).Encode(payload)
	}
}

// harness 是查询用例的测试环境。
type harness struct {
	t            *testing.T
	home         string
	paths        storage.Paths
	repo         *session.Repository
	installation install.Installation
	env          []string
	facts        *controlFacts
	server       *httptest.Server
	port         int
	client       *control.Client
	clock        fixedClock

	mu      sync.Mutex
	counter int
	// lanURLs 是注入的 LAN 快照；state 与探测重算默认一致。
	lanURLs []string
}

// newHarness 构造测试环境。
//
// HOME 使用短临时目录：starting 把 expectedMain 编码进 metadata 文件名，长路径会触到文件名上限。
func newHarness(t *testing.T) *harness {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "w2x-q-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: openLocks{}})
	if err != nil {
		t.Fatalf("session.NewRepository: %v", err)
	}
	facts := &controlFacts{}
	server := httptest.NewServer(facts.handler())
	t.Cleanup(server.Close)
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("server port: %v", err)
	}
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	h := &harness{
		t:      t,
		home:   home,
		paths:  paths,
		repo:   repository,
		env:    []string{"PATH=/usr/bin:/bin"},
		facts:  facts,
		server: server,
		port:   port,
		client: client,
		clock:  fixedClock{now: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)},
	}
	h.installation = install.Installation{
		Version:         seedVersion,
		StartingVersion: "8.0.3",
		PackageRoot:     filepath.Join(home, "whistle"),
		CliEntry:        filepath.Join(home, "whistle", "bin", "whistle.js"),
		MainEntry:       filepath.Join(home, "whistle", "index.js"),
		NodeExecutable:  filepath.Join(home, "bin", "node"),
		WhistleDataBase: filepath.Join(home, "whistle-data"),
		WhistleDataRoot: filepath.Join(home, "whistle-data", ".whistle"),
		CustomDirsRoot:  filepath.Join(home, "whistle-data", ".whistle", "custom_dirs"),
	}
	h.lanURLs = []string{"http://192.0.2.10:" + strconv.Itoa(port)}
	return h
}

// newUUID 生成确定性的 UUID v4。
func (h *harness) newUUID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.counter++
	return fmt.Sprintf("70000000-0000-4000-8000-%012d", h.counter)
}

// fixedClockInstance 返回固定时钟。
func (h *harness) fixedClockInstance() session.Clock { return h.clock }

// useCaseOptions 覆盖 harness 的默认注入端口。
type useCaseOptions struct {
	// EnvLookup 覆盖 W2X_SESSION 读取。
	EnvLookup session.EnvLookup
	// Workspaces 覆盖最近 attachment 端口。
	Workspaces session.WorkspaceAttachments
	// Receipts 覆盖 kill 回执端口。
	Receipts session.KillReceipts
	// Limits 覆盖探测预算。
	Limits Limits
	// Attachments 覆盖只读 attachment 注册表观察端口。
	Attachments AttachmentSnapshotter
	// Identity 覆盖进程身份端口（stats 的观察者 liveness）。
	Identity process.Identity
	// Processes 覆盖进程表采样端口（stats 的 Whistle 进程树）。
	Processes ProcessSampler
	// Sleep 覆盖 stats 的 CPU 窗口等待。
	Sleep func(ctx context.Context, d time.Duration) error
}

// useCase 构造使用默认端口的被测用例。
func (h *harness) useCase(prover OwnershipProver) *UseCase {
	return h.useCaseWith(prover, useCaseOptions{})
}

// useCaseWithLimits 构造自定义预算的用例。
func (h *harness) useCaseWithLimits(prover OwnershipProver, limits Limits) *UseCase {
	return h.useCaseWith(prover, useCaseOptions{Limits: limits})
}

// useCaseWithEnv 构造自定义 W2X_SESSION 读取的用例。
func (h *harness) useCaseWithEnv(prover OwnershipProver, lookup session.EnvLookup) *UseCase {
	return h.useCaseWith(prover, useCaseOptions{EnvLookup: lookup})
}

// useCaseWithWorkspaces 构造自定义 attachment 端口的用例。
func (h *harness) useCaseWithWorkspaces(prover OwnershipProver, workspaces session.WorkspaceAttachments) *UseCase {
	return h.useCaseWith(prover, useCaseOptions{Workspaces: workspaces})
}

// useCaseWithReceipts 构造自定义 kill 回执端口的用例。
func (h *harness) useCaseWithReceipts(prover OwnershipProver, receipts session.KillReceipts) *UseCase {
	return h.useCaseWith(prover, useCaseOptions{Receipts: receipts})
}

// useCaseWith 构造被测用例。
func (h *harness) useCaseWith(prover OwnershipProver, options useCaseOptions) *UseCase {
	h.t.Helper()
	provisioned, err := provision.New(provision.Deps{
		Paths:    h.paths,
		Process:  stubProcess{},
		Identity: process.New(process.Options{}),
		Clock:    h.clock,
		ControlClient: func(int) (*control.Client, error) {
			return h.client, nil
		},
		Environment: func() []string { return h.env },
	})
	if err != nil {
		h.t.Fatalf("provision.New: %v", err)
	}
	useCase, err := New(Deps{
		Paths:      h.paths,
		Repository: h.repo,
		Provision:  provisioned,
		Prover:     prover,
		LanURLs: func(int) []string {
			h.mu.Lock()
			defer h.mu.Unlock()
			return append([]string(nil), h.lanURLs...)
		},
		EnvLookup:   options.EnvLookup,
		Workspaces:  options.Workspaces,
		Attachments: options.Attachments,
		Receipts:    options.Receipts,
		Identity:    options.Identity,
		Processes:   options.Processes,
		Sleep:       options.Sleep,
		Limits:      options.Limits,
	})
	if err != nil {
		h.t.Fatalf("query.New: %v", err)
	}
	return useCase
}

// setLanURLs 修改注入的 LAN 快照（用于制造 LAN 漂移）。
func (h *harness) setLanURLs(urls []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lanURLs = append([]string(nil), urls...)
}

// planFor 构造与 seed state 一致的启动计划。
func (h *harness) planFor(sessionID string) plan.Plan {
	h.t.Helper()
	built, err := plan.Build(plan.Options{
		Paths:            h.paths,
		Installation:     h.installation,
		SessionID:        sessionID,
		StorageSuffix:    seedSuffix,
		CandidateID:      "cand-seed",
		Port:             h.port,
		RequestCacheSize: seedCacheSize,
		IdentityNonce:    seedNonce,
		Plugins:          plan.PluginInput{AllowGlobal: true},
		SourceEnv:        h.env,
	})
	if err != nil {
		h.t.Fatalf("plan.Build: %v", err)
	}
	return built
}

// meta 构造共享身份。
func (h *harness) meta(name, sessionID, operationID string, revision int) session.Meta {
	return session.Meta{
		SchemaVersion:       session.StateSchemaVersion,
		Revision:            revision,
		ID:                  sessionID,
		Name:                name,
		Kind:                session.KindManaged,
		CreationOperationID: operationID,
		LaunchIntent: session.LaunchIntent{
			RequestCache: session.RequestCacheSetting{Size: seedCacheSize, Source: session.SourceDefault},
			Plugins:      session.PluginPlan{Mode: session.PluginModeDefault, Requested: []session.RequestedPlugin{}},
		},
		Attachments: []session.Attachment{},
		CreatedAt:   seedNow,
		UpdatedAt:   seedNow,
	}
}

// creatingOperation 构造创建 operation 证据。
func (h *harness) creatingOperation(operationID string) session.CreatingOperation {
	workspace := filepath.Join(h.home, "workspace")
	return session.CreatingOperation{
		Kind:                    "new",
		OperationID:             operationID,
		IncarnationID:           h.newUUID(),
		NormalizedOptionsDigest: "b1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
		AutoAttachPlan: session.AutoAttachPlan{
			OperationID:   operationID,
			BindingID:     h.newUUID(),
			Cwd:           workspace,
			BindingRoot:   workspace,
			WorkspaceHash: "c1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
		},
	}
}

// managedStorage 把启动计划投影成 durable storage 快照。
func (h *harness) managedStorage(p plan.Plan) session.ManagedStorage {
	return session.ManagedStorageFromPlan(provision.CandidatePlanFrom(p, 0))
}

// runFromPlan 用计划构造运行身份。
func (h *harness) runFromPlan(p plan.Plan, incarnationID, attemptID string) session.CurrentRun {
	h.t.Helper()
	requestedPort := p.Port
	return session.CurrentRun{
		IncarnationID:    incarnationID,
		AttemptID:        attemptID,
		CandidateID:      p.CandidateID,
		RequestedPort:    &requestedPort,
		Storage:          h.managedStorage(p),
		Installation:     provision.InstallationFromInstall(p.Installation),
		ChildEnvironment: provision.ChildEnvironmentFromPlan(p),
		ExpectedMain:     p.ExpectedMain,
		MetadataFile:     p.MetadataFile,
		ErrorFile:        p.ErrorFile,
		IdentityKey:      p.IdentityKey,
		IdentityNonce:    p.IdentityNonce,
		Metadata:         session.StartingMetadata{Main: p.ExpectedMain, Storage: p.Storage},
		APIPID:           seedPID,
		ProcessStartID:   seedStartID,
		WhistleVersion:   h.installation.Version,
		Proxy: session.ProxyAddress{
			BindHost:   session.BindHost,
			Port:       p.Port,
			ControlURL: "http://127.0.0.1:" + strconv.Itoa(p.Port),
			LanURLs:    append([]string(nil), h.lanURLs...),
			ObservedAt: seedNow,
		},
		StartedAt: seedNow,
	}
}

// candidate 构造 candidate-planned 阶段的候选证据。
func (h *harness) candidate(p plan.Plan) session.CandidateAttempt {
	return session.CandidateAttempt{
		Stage:      session.CandidateStagePlanned,
		Plan:       provision.CandidatePlanFrom(p, 0),
		PreparedAt: seedNow,
	}
}

// writeState 直接把校验过的 state 写入 `sessions/<uuid>/session.json`。
//
// 查询是只读用例：测试不需要走 mutation 锁/CAS 流程，只要保证写出的 state 能通过 DecodeState。
func (h *harness) writeState(state session.State) {
	h.t.Helper()
	document, err := session.EncodeState(state)
	if err != nil {
		h.t.Fatalf("EncodeState(%T): %v", state, err)
	}
	directory := filepath.Join(h.paths.SessionsRoot(), state.Identity().ID)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		h.t.Fatalf("mkdir session: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(filepath.Join(directory, "session.json"), document); err != nil {
		h.t.Fatalf("write state: %v", err)
	}
}

// writeName 写入 active name 记录。
func (h *harness) writeName(name, sessionID, operationID string) {
	h.t.Helper()
	record := session.NewNameRecord(name, sessionID, operationID, h.clock).Activated(h.clock)
	document, err := session.EncodeNameRecord(record)
	if err != nil {
		h.t.Fatalf("EncodeNameRecord: %v", err)
	}
	if err := os.MkdirAll(h.paths.NamesRoot(), 0o700); err != nil {
		h.t.Fatalf("mkdir names: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(filepath.Join(h.paths.NamesRoot(), name+".json"), document); err != nil {
		h.t.Fatalf("write name record: %v", err)
	}
}

// sessionName 生成互不相同的合法 session name。
func (h *harness) sessionName(prefix string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.counter++
	return fmt.Sprintf("%s-%d", prefix, h.counter)
}

// running 写入一个 running state 与它的 name 索引。
//
// attachments 用于覆盖“state 里已有 workspace 绑定”的目标解析分支。
func (h *harness) running(name string, attachments ...session.Attachment) (*session.RunningState, plan.Plan) {
	h.t.Helper()
	sessionID := h.newUUID()
	operationID := h.newUUID()
	p := h.planFor(sessionID)
	state := &session.RunningState{
		Meta:           h.meta(name, sessionID, operationID, 3),
		Status:         session.StatusRunning,
		Storage:        h.managedStorage(p),
		CurrentRun:     h.runFromPlan(p, h.newUUID(), operationID),
		CreationCommit: nil,
		FailureAudit:   []session.FailureAuditEntry{},
	}
	if len(attachments) > 0 {
		state.Attachments = attachments
	}
	h.writeName(name, sessionID, operationID)
	h.writeState(state)
	return state, p
}

// activeRound 构造指定 phase 的 open Round 指针。
func activeRound(phase session.RoundPhase) *session.ActiveRound {
	round := &session.ActiveRound{
		RoundID: "90000000-0000-4000-8000-000000000001", RecordName: "login", Generation: 1, Phase: phase,
	}
	switch phase {
	case session.RoundPhaseRegistering:
		round.StartOperationID = stringPtr("90000000-0000-4000-8000-000000000002")
	case session.RoundPhaseCompleting:
		round.CompletionCheckpoint = stringPtr("completion-ready")
	case session.RoundPhaseAborting:
		round.AbortOwner = stringPtr("90000000-0000-4000-8000-000000000003")
	}
	return round
}

// runningWithRound 写入一个 running + open Round 的 state。
func (h *harness) runningWithRound(name string, phase session.RoundPhase) *session.RunningState {
	h.t.Helper()
	state, _ := h.running(name)
	state.ActiveRound = activeRound(phase)
	h.writeState(state)
	return state
}

// stopped 写入一个 stopped state 与它的 name 索引。
func (h *harness) stopped(name string) *session.StoppedState {
	h.t.Helper()
	sessionID := h.newUUID()
	operationID := h.newUUID()
	p := h.planFor(sessionID)
	storageValue := h.managedStorage(p)
	state := &session.StoppedState{
		Meta:    h.meta(name, sessionID, operationID, 4),
		Status:  session.StatusStopped,
		Storage: storageValue,
		LastRun: session.LastRun{
			IncarnationID:  h.newUUID(),
			Storage:        storageValue.LogicalStorage,
			WhistleVersion: h.installation.Version,
			BindHost:       session.BindHost,
			Port:           p.Port,
			LanURLs:        append([]string(nil), h.lanURLs...),
			StartedAt:      seedNow,
			StoppedAt:      seedLater,
		},
		Resources: session.StoppedResources{
			AttemptID:        operationID,
			CandidateID:      p.CandidateID,
			Installation:     provision.InstallationFromInstall(p.Installation),
			ChildEnvironment: provision.ChildEnvironmentFromPlan(p),
			ExpectedMain:     p.ExpectedMain,
			MetadataFile:     p.MetadataFile,
			ErrorFile:        p.ErrorFile,
		},
		FailureAudit: []session.FailureAuditEntry{},
	}
	h.writeName(name, sessionID, operationID)
	h.writeState(state)
	return state
}

// creating 写入一个 reserved 阶段的 creating state。
func (h *harness) creating(name string) *session.CreatingState {
	h.t.Helper()
	sessionID := h.newUUID()
	operationID := h.newUUID()
	state := &session.CreatingState{
		Meta:              h.meta(name, sessionID, operationID, 1),
		Status:            session.StatusCreating,
		Stage:             session.StageReserved,
		Operation:         h.creatingOperation(operationID),
		Candidate:         nil,
		RetiredCandidates: []session.RetiredCandidate{},
		FailureAudit:      []session.FailureAuditEntry{},
	}
	h.writeName(name, sessionID, operationID)
	h.writeState(state)
	return state
}

// starting 写入一个 candidate-planned 阶段的 starting state。
func (h *harness) starting(name string) *session.StartingState {
	h.t.Helper()
	sessionID := h.newUUID()
	operationID := h.newUUID()
	p := h.planFor(sessionID)
	storageValue := h.managedStorage(p)
	state := &session.StartingState{
		Meta:    h.meta(name, sessionID, operationID, 5),
		Status:  session.StatusStarting,
		Storage: storageValue,
		LastRun: session.LastRun{
			IncarnationID:  h.newUUID(),
			Storage:        storageValue.LogicalStorage,
			WhistleVersion: h.installation.Version,
			BindHost:       session.BindHost,
			Port:           p.Port,
			LanURLs:        append([]string(nil), h.lanURLs...),
			StartedAt:      seedNow,
			StoppedAt:      seedLater,
		},
		Operation: session.StartOperation{
			Kind:          "start",
			OperationID:   operationID,
			IncarnationID: h.newUUID(),
			Stage:         session.CreationStage(session.CandidateStagePlanned),
		},
		Candidate:         h.candidate(p),
		RetiredCandidates: []session.RetiredCandidate{},
		FailureAudit:      []session.FailureAuditEntry{},
	}
	h.writeName(name, sessionID, operationID)
	h.writeState(state)
	return state
}

// stopping 写入一个 proof-verified 阶段的 stopping state。
func (h *harness) stopping(name string) *session.StoppingState {
	h.t.Helper()
	sessionID := h.newUUID()
	operationID := h.newUUID()
	p := h.planFor(sessionID)
	storageValue := h.managedStorage(p)
	state := &session.StoppingState{
		Meta:    h.meta(name, sessionID, operationID, 6),
		Status:  session.StatusStopping,
		Storage: storageValue,
		Operation: session.StopOperation{
			Kind:        "stop",
			OperationID: operationID,
			Stage:       session.StopProofVerified,
			TargetRun:   h.runFromPlan(p, h.newUUID(), operationID),
			Checkpoints: []session.StoppingStage{session.StopProofVerified},
		},
		Residuals:    []session.Residual{},
		FailureAudit: []session.FailureAuditEntry{},
	}
	h.writeName(name, sessionID, operationID)
	h.writeState(state)
	return state
}

// killing 写入一个未分配 storage 的 killing state。
func (h *harness) killing(name string) *session.KillingState {
	h.t.Helper()
	sessionID := h.newUUID()
	operationID := h.newUUID()
	state := &session.KillingState{
		Meta:   h.meta(name, sessionID, operationID, 7),
		Status: session.StatusKilling,
		Operation: session.KillOperation{
			Kind:        "kill",
			OperationID: operationID,
			ReceiptID:   h.newUUID(),
			Stage:       session.KillCommitted,
			Target:      session.KillingTarget{Kind: session.KillTargetUnallocated},
			Resources: session.KillResources{
				Process:           session.KillResourcePending,
				Sidecars:          session.KillResourcePending,
				Storage:           session.KillResourcePending,
				Runtime:           session.KillResourcePending,
				Operations:        session.KillResourcePending,
				Config:            session.KillResourcePending,
				State:             session.KillResourcePending,
				WorkspaceBindings: session.KillResourcePending,
			},
		},
		Residuals:    []session.Residual{},
		FailureAudit: []session.FailureAuditEntry{},
	}
	h.writeName(name, sessionID, operationID)
	h.writeState(state)
	return state
}

// recovering 写入 needs-recovery/origin=new（reserved 阶段）state。
func (h *harness) recovering(name string) *session.RecoveringNewState {
	h.t.Helper()
	sessionID := h.newUUID()
	operationID := h.newUUID()
	state := &session.RecoveringNewState{
		Meta:              h.meta(name, sessionID, operationID, 8),
		Status:            session.StatusNeedsRecovery,
		Origin:            session.RecoveryOriginNew,
		Operation:         h.creatingOperation(operationID),
		Stage:             session.StageReserved,
		Candidate:         nil,
		RetiredCandidates: []session.RetiredCandidate{},
		PriorError: session.PriorError{
			Category: "operational", Code: "WHISTLE_START_FAILED", Message: "failed",
			Details: map[string]any{},
		},
		Residuals:    []session.Residual{},
		FailureAudit: []session.FailureAuditEntry{},
	}
	h.writeName(name, sessionID, operationID)
	h.writeState(state)
	return state
}

// lockArtifactsPresent 报告锁根目录或其物化目录是否存在。
//
// 只读命令不允许创建它们；测试用它证明查询没有走 mutation 路径。
func lockArtifactsPresent(t *testing.T, locksRoot string) bool {
	t.Helper()
	if _, err := os.Lstat(locksRoot); err == nil {
		return true
	} else if !os.IsNotExist(err) {
		t.Fatalf("lstat locks root: %v", err)
	}
	return false
}

// fileBytes 返回某个路径的字节内容；不存在返回 nil。
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}
