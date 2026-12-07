package observers

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/testutil/processenv"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
)

// 生产装配测试用的固定事实：它们只用于构造一份能通过 DecodeState 的 running state。
const (
	productionSuffix    = "0123456789abcdef0123456789abcdef"
	productionNonce     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	productionPID       = 4242
	productionStartID   = "linux-proc-v1:11111111-1111-1111-1111-111111111111:7"
	productionTimestamp = "2026-11-06T10:00:00.000Z"
)

// productionLocks 满足 Repository 的构造要求。
//
// observer fence 只读 state，任何真实加锁尝试都说明越界；这里让 AssertOwned 直接通过，不伪造加锁
// 语义（本包不获取锁）。
type productionLocks struct{}

// AssertOwned 总是通过。
func (productionLocks) AssertOwned(*lock.Handle) error { return nil }

// TestRegisterWithProductionWiring 用真实构造函数（不注入任何假依赖）走完整写入路径。
//
// 它覆盖“生产装配漏依赖”的历史 bug：Paths 来自临时 HOME，State 是真实的 *session.Repository，
// Identity/Now/SelfMetrics 全部使用生产默认值，因此进程身份采集、fence 读取、原子写与自身资源采集
// 都会真实执行。平台内核数据不可读时，身份采集会 fail closed，本用例断言这个错误而不是
// 改用测试专用身份实现。
func TestRegisterWithProductionWiring(t *testing.T) {
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: productionLocks{}})
	if err != nil {
		t.Fatalf("session.NewRepository: %v", err)
	}
	sessionID, incarnation := seedRunningState(t, home, paths)
	writer, err := Register(Options{
		Paths:       paths,
		State:       repository,
		SessionID:   sessionID,
		Incarnation: incarnation,
		Command:     CommandTrafficWait,
	})
	if !processTableAvailable() {
		if err == nil {
			t.Fatalf("Register must fail closed without a process birth identity")
		}
		t.Logf("process birth identity unavailable in this sandbox: %v", err)
		return
	}
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := writer.Close(); closeErr != nil {
			t.Fatalf("Close: %v", closeErr)
		}
	})
	target, err := paths.ObserversFile(sessionID, writer.ObservationID())
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	state := readState(t, target)
	if state.SessionID != sessionID || state.Incarnation != incarnation {
		t.Fatalf("state identity = %+v", state)
	}
	if state.Process.PID != os.Getpid() || state.Process.ProcessStartID == "" {
		t.Fatalf("process = %+v", state.Process)
	}
	// 生产 SelfMetrics 必须真的采集到可用的 goroutine 数与 CPU 时间；取不到的项才是 null。
	if state.Self.Goroutines == nil || *state.Self.Goroutines <= 0 {
		t.Fatalf("goroutines = %v", state.Self.Goroutines)
	}
	if state.Self.CPUMs == nil {
		t.Fatalf("cumulative cpu must be available on darwin/linux")
	}
	// 用真实身份读回：自己的观察者必须是 alive。
	reader, err := NewReader(ReaderDeps{Paths: paths, Identity: process.New(process.Options{})})
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	entries, err := reader.Read(sessionID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(entries) != 1 || entries[0].Status != StatusAlive {
		t.Fatalf("entries = %+v", entries)
	}
}

// processTableAvailable 独立检查平台身份数据可读性，不依赖 ps。
func processTableAvailable() bool {
	return processenv.IdentityError() == nil
}

// seedRunningState 在临时 HOME 里写一份能通过 DecodeState 的 running state。
//
// 它用真实 plan.Build 派生运行身份（不做手写 JSON 夹具），这样 observer fence 读到的是与生产一致的
// durable state 形状。
func seedRunningState(t *testing.T, home string, paths storage.Paths) (string, string) {
	t.Helper()
	sessionID := "70000000-0000-4000-8000-0000000000c1"
	incarnation := "70000000-0000-4000-8000-0000000000c2"
	installation := install.Installation{
		Version:         "2.10.9",
		StartingVersion: "8.0.3",
		PackageRoot:     filepath.Join(home, "whistle"),
		CliEntry:        filepath.Join(home, "whistle", "bin", "whistle.js"),
		MainEntry:       filepath.Join(home, "whistle", "index.js"),
		NodeExecutable:  filepath.Join(home, "bin", "node"),
		WhistleDataBase: filepath.Join(home, "whistle-data"),
		WhistleDataRoot: filepath.Join(home, "whistle-data", ".whistle"),
		CustomDirsRoot:  filepath.Join(home, "whistle-data", ".whistle", "custom_dirs"),
	}
	built, err := plan.Build(plan.Options{
		Paths:            paths,
		Installation:     installation,
		SessionID:        sessionID,
		StorageSuffix:    productionSuffix,
		CandidateID:      "cand-seed",
		Port:             8899,
		RequestCacheSize: 3000,
		IdentityNonce:    productionNonce,
		Plugins:          plan.PluginInput{AllowGlobal: true},
		SourceEnv:        []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("plan.Build: %v", err)
	}
	storageValue := session.ManagedStorageFromPlan(provision.CandidatePlanFrom(built, 0))
	requestedPort := built.Port
	state := &session.RunningState{
		Meta: session.Meta{
			SchemaVersion:       session.StateSchemaVersion,
			Revision:            3,
			ID:                  sessionID,
			Name:                "observers-seed",
			Kind:                session.KindManaged,
			CreationOperationID: "70000000-0000-4000-8000-0000000000c3",
			LaunchIntent: session.LaunchIntent{
				RequestCache: session.RequestCacheSetting{Size: 3000, Source: session.SourceDefault},
				Plugins:      session.PluginPlan{Mode: session.PluginModeDefault, Requested: []session.RequestedPlugin{}},
			},
			Attachments: []session.Attachment{},
			CreatedAt:   productionTimestamp,
			UpdatedAt:   productionTimestamp,
		},
		Status:  session.StatusRunning,
		Storage: storageValue,
		CurrentRun: session.CurrentRun{
			IncarnationID:    incarnation,
			AttemptID:        "70000000-0000-4000-8000-0000000000c3",
			CandidateID:      built.CandidateID,
			RequestedPort:    &requestedPort,
			Storage:          storageValue,
			Installation:     provision.InstallationFromInstall(installation),
			ChildEnvironment: provision.ChildEnvironmentFromPlan(built),
			ExpectedMain:     built.ExpectedMain,
			MetadataFile:     built.MetadataFile,
			ErrorFile:        built.ErrorFile,
			IdentityKey:      built.IdentityKey,
			IdentityNonce:    built.IdentityNonce,
			Metadata:         session.StartingMetadata{Main: built.ExpectedMain, Storage: built.Storage},
			APIPID:           productionPID,
			ProcessStartID:   productionStartID,
			WhistleVersion:   installation.Version,
			Proxy: session.ProxyAddress{
				BindHost:   session.BindHost,
				Port:       built.Port,
				ControlURL: "http://127.0.0.1:" + strconv.Itoa(built.Port),
				LanURLs:    []string{},
				ObservedAt: productionTimestamp,
			},
			StartedAt: productionTimestamp,
		},
		CreationCommit: nil,
		ActiveRound:    nil,
		FailureAudit:   []session.FailureAuditEntry{},
	}
	document, err := session.EncodeState(state)
	if err != nil {
		t.Fatalf("session.EncodeState: %v", err)
	}
	directory := filepath.Join(paths.SessionsRoot(), sessionID)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir session: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(filepath.Join(directory, "session.json"), document); err != nil {
		t.Fatalf("write state: %v", err)
	}
	return sessionID, incarnation
}
